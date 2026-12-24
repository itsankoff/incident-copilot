package kubernetes

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"

	"github.com/itsankoff/incident-copilot/internal/sensor"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

const stuckRollout = "StuckRollout"

// podRules are the Detectors that watch Pods (ADR 0002 D5).
var podRules = []podRule{
	{"CrashLoopBackOff", signal.Critical, 10 * time.Minute, crashLoop},
	{"OOMKilled", signal.Critical, oomWindow, oomKilled},
	{"ImagePullBackOff", signal.Warning, time.Minute, imagePull},
	{"FailedScheduling", signal.Warning, time.Minute, failedScheduling},
}

// Detectors returns every built-in Detector for location's namespaces except
// those named in off. They read only the Kubernetes API: Pods and Deployments
// through api, and the metadata of their owners through meta.
func Detectors(api clientset.Interface, meta metadata.Interface, location string, namespaces, off []string) ([]sensor.Detector, error) {
	o := &owners{api: api, meta: meta, location: location, resources: map[string]*metav1.APIResourceList{}}
	names := []string{stuckRollout}
	all := []sensor.Detector{&rolloutDetector{owners: o, namespaces: namespaces,
		stuck: map[string]signal.Target{}, firing: map[signal.Target]time.Time{}}}
	for _, r := range podRules {
		names = append(names, r.name)
		all = append(all, &podDetector{podRule: r, owners: o, namespaces: namespaces, firing: map[signal.Target]episode{}})
	}
	for _, name := range off {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("no Detector %q to turn off, want one of %s", name, strings.Join(names, ", "))
		}
	}
	var on []sensor.Detector
	for i, d := range all {
		if !slices.Contains(off, names[i]) {
			on = append(on, d)
		}
	}
	return on, nil
}

// podRule is the rule of a Detector that watches Pods.
type podRule struct {
	name         string
	severity     signal.Severity
	resolveAfter time.Duration // this long with nothing bad on the Target's pods resolves
	// state reports whether p fires the rule at now, and when p was last bad:
	// now if it still is, zero if never. since returns when the Detector first
	// saw the named container of p in the state it is asked about, for states
	// the API puts no time on; not asking at one Check forgets it.
	state func(p *corev1.Pod, now time.Time, since func(container string) time.Time) (fire bool, lastBad time.Time)
}

// podDetector is a Detector that applies one podRule to every Pod.
type podDetector struct {
	podRule
	owners     *owners
	namespaces []string

	firing  map[signal.Target]episode
	waiting map[string]time.Time // what since remembers, by pod UID and container
}

type episode struct{ startsAt, lastBad time.Time }

// Check reads the Location's Pods at now and returns the Signals that started
// firing or resolved since the last Check. A Target that is firing stays
// firing until it resolves, so a failed Check changes nothing.
func (d *podDetector) Check(ctx context.Context, now time.Time) ([]signal.Signal, error) {
	type state struct {
		fire    bool
		lastBad time.Time
	}
	seen := map[signal.Target]state{}
	waiting := map[string]time.Time{}
	for _, ns := range d.namespaces {
		list, err := d.owners.api.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			p := &list.Items[i]
			fire, lastBad := d.state(p, now, func(container string) time.Time {
				key := string(p.UID) + "/" + container
				at, ok := d.waiting[key]
				if !ok {
					at = now
				}
				waiting[key] = at
				return at
			})
			if now.Sub(lastBad) >= d.resolveAfter {
				continue // nothing recent on this pod
			}
			t, err := d.owners.target(ctx, "Pod", p)
			if err != nil {
				return nil, err
			}
			s := seen[t]
			s.fire = s.fire || fire
			s.lastBad = later(s.lastBad, lastBad)
			seen[t] = s
		}
	}
	d.waiting = waiting

	var out []signal.Signal
	for t, s := range seen {
		if e, ok := d.firing[t]; ok {
			e.lastBad = later(e.lastBad, s.lastBad)
			d.firing[t] = e
		} else if s.fire {
			d.firing[t] = episode{startsAt: now, lastBad: s.lastBad}
			out = append(out, detected(d.name, d.severity, t, signal.Firing, now, nil))
		}
	}
	for t, e := range d.firing {
		if now.Sub(e.lastBad) >= d.resolveAfter {
			delete(d.firing, t)
			out = append(out, detected(d.name, d.severity, t, signal.Resolved, e.startsAt, &now))
		}
	}
	return sorted(out), nil
}

// crashLoop fires when a container has waited in CrashLoopBackOff for a
// minute. A pod is bad while one waits there, and when one last terminated.
//
// A container in CrashLoopBackOff waits from the end of its last run, so its
// wait is read from the API and survives a Sensor restart.
func crashLoop(p *corev1.Pod, now time.Time, _ func(string) time.Time) (fire bool, lastBad time.Time) {
	for _, cs := range containers(p) {
		var died time.Time
		if term := cs.LastTerminationState.Terminated; term != nil {
			died = term.FinishedAt.Time
		}
		if w := cs.State.Waiting; w != nil && w.Reason == "CrashLoopBackOff" {
			lastBad = now
			fire = fire || !died.IsZero() && now.Sub(died) >= time.Minute
			continue
		}
		lastBad = later(lastBad, died)
	}
	return fire, lastBad
}

// oomWindow is how long an OOM kill counts, from the kill itself, so a Sensor
// restart neither forgets a recent one nor fires for an old one.
const oomWindow = 15 * time.Minute

// oomKilled fires at once when a container was restarted after an OOM kill.
func oomKilled(p *corev1.Pod, now time.Time, _ func(string) time.Time) (fire bool, lastBad time.Time) {
	for _, cs := range containers(p) {
		if term := cs.LastTerminationState.Terminated; term != nil && term.Reason == "OOMKilled" && cs.RestartCount > 0 {
			lastBad = later(lastBad, term.FinishedAt.Time)
		}
	}
	return now.Sub(lastBad) < oomWindow, lastBad
}

// imagePull fires when a container has waited for its image for two minutes.
// The API does not say since when, so a restarted Sensor counts them again.
// That is well within the 10 minutes after which its Signal would expire.
func imagePull(p *corev1.Pod, now time.Time, since func(string) time.Time) (fire bool, lastBad time.Time) {
	for _, cs := range containers(p) {
		if w := cs.State.Waiting; w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull") {
			lastBad = now
			fire = now.Sub(since(cs.Name)) >= 2*time.Minute || fire
		}
	}
	return fire, lastBad
}

// failedScheduling fires when a pod has been unschedulable for three minutes.
func failedScheduling(p *corev1.Pod, now time.Time, _ func(string) time.Time) (fire bool, lastBad time.Time) {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return now.Sub(c.LastTransitionTime.Time) >= 3*time.Minute, now
		}
	}
	return false, time.Time{}
}

func containers(p *corev1.Pod) []corev1.ContainerStatus {
	return slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses)
}

// rolloutDetector is the stuck rollout Detector. It fires when a Deployment
// exceeds its progress deadline, and resolves when its new ReplicaSet is
// available. In between, a new rollout that is still progressing resolves
// nothing. A Deployment that is gone is no longer stuck.
type rolloutDetector struct {
	owners     *owners
	namespaces []string

	stuck  map[string]signal.Target // by the Deployment's namespace/name
	firing map[signal.Target]time.Time
}

// Check reads the Location's Deployments at now and returns the Signals that
// started firing or resolved since the last Check. A failed Check changes
// nothing.
func (d *rolloutDetector) Check(ctx context.Context, now time.Time) ([]signal.Signal, error) {
	stuck := map[string]signal.Target{}
	for _, ns := range d.namespaces {
		list, err := d.owners.api.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			dep := &list.Items[i]
			key := dep.Namespace + "/" + dep.Name
			t, was := d.stuck[key]
			switch exceeded, available := progress(dep); {
			case available:
				continue
			case !was && !exceeded:
				continue
			case !was:
				if t, err = d.owners.target(ctx, "Deployment", dep); err != nil {
					return nil, err
				}
			}
			stuck[key] = t
		}
	}
	d.stuck = stuck

	var out []signal.Signal
	still := map[signal.Target]bool{}
	for t := range maps.Values(stuck) {
		still[t] = true
		if _, ok := d.firing[t]; !ok {
			d.firing[t] = now
			out = append(out, detected(stuckRollout, signal.Warning, t, signal.Firing, now, nil))
		}
	}
	for t, startsAt := range d.firing {
		if !still[t] {
			delete(d.firing, t)
			out = append(out, detected(stuckRollout, signal.Warning, t, signal.Resolved, startsAt, &now))
		}
	}
	return sorted(out), nil
}

// progress reads dep's Progressing condition: whether its rollout exceeded
// its deadline, and whether it completed.
func progress(dep *appsv1.Deployment) (exceeded, available bool) {
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing {
			return c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded",
				c.Status == corev1.ConditionTrue && c.Reason == "NewReplicaSetAvailable"
		}
	}
	return false, false
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// detected is the Signal of Detector name about t.
func detected(name string, severity signal.Severity, t signal.Target, status signal.Status, startsAt time.Time, endsAt *time.Time) signal.Signal {
	return signal.Signal{
		Key: signal.DetectorKey(name, t), Name: name, Status: status, SourceState: string(status),
		Severity: severity, SeverityRaw: string(severity), StartsAt: startsAt, EndsAt: endsAt, Target: &t,
	}
}

func sorted(sigs []signal.Signal) []signal.Signal {
	slices.SortFunc(sigs, func(a, b signal.Signal) int { return strings.Compare(a.Key, b.Key) })
	return sigs
}
