// Package kubernetes is the Kubernetes side of the platform seam: the Sensor's
// evidence tools, Detectors, and the Executor's Actions (ADR 0002 D6). Only
// main imports it.
package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/sensor"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// InCluster returns the tools, and the Detectors for location's namespaces,
// reading the API with the pod's ServiceAccount.
func InCluster(location string, namespaces []string) ([]evidence.Tool, []sensor.Detector, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	c, meta, err := readClients(cfg)
	if err != nil {
		return nil, nil, err
	}
	return Tools(c, namespaces), []sensor.Detector{NewCrashLoop(c, meta, location, namespaces)}, nil
}

// Tools returns the evidence tools reading through c. Their health checks
// read the allowlisted namespaces; the Sensor enforces that queries do.
func Tools(c clientset.Interface, namespaces []string) []evidence.Tool {
	return []evidence.Tool{
		tool{"workload_state", c, namespaces, append(workloads(), pods), workloadState},
		tool{"events", c, namespaces, append(workloads(), pods, podEvents), events},
		tool{"changes", c, namespaces, workloads(), changes},
		tool{"list_workloads", c, namespaces, []probe{deployments, statefulSets, daemonSets, cronJobs, jobs}, listWorkloads},
	}
}

type tool struct {
	name       string
	c          clientset.Interface
	namespaces []string
	probes     []probe
	run        func(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error)
}

// probe reads at most one object of a resource a tool depends on.
type probe func(ctx context.Context, c clientset.Interface, namespace string) error

var one = metav1.ListOptions{Limit: 1}

// workloads are the probes for what read reads, whatever the Target's kind.
func workloads() []probe {
	return []probe{deployments, replicaSets, statefulSets, daemonSets, cronJobs, jobs}
}

func deployments(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.AppsV1().Deployments(ns).List(ctx, one)
	return err
}

func replicaSets(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.AppsV1().ReplicaSets(ns).List(ctx, one)
	return err
}

func statefulSets(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.AppsV1().StatefulSets(ns).List(ctx, one)
	return err
}

func daemonSets(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.AppsV1().DaemonSets(ns).List(ctx, one)
	return err
}

func cronJobs(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.BatchV1().CronJobs(ns).List(ctx, one)
	return err
}

func jobs(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.BatchV1().Jobs(ns).List(ctx, one)
	return err
}

func pods(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.CoreV1().Pods(ns).List(ctx, one)
	return err
}

func podEvents(ctx context.Context, c clientset.Interface, ns string) error {
	_, err := c.CoreV1().Events(ns).List(ctx, one)
	return err
}

// Check passes when every probe reads some allowlisted namespace, so one
// namespace that was deleted or lacks its RoleBinding does not take the tool
// away from the others.
func (t tool) Check(ctx context.Context) error {
	var errs []error
	for _, ns := range t.namespaces {
		err := t.probe(ctx, ns)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (t tool) probe(ctx context.Context, namespace string) error {
	for _, p := range t.probes {
		if err := p(ctx, t.c, namespace); err != nil {
			return err
		}
	}
	return nil
}

func (t tool) Name() string { return t.name }

func (t tool) Run(ctx context.Context, q evidence.Query) (json.RawMessage, error) {
	v, err := t.run(ctx, t.c, q)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

type workload struct {
	uid    types.UID
	spec   any
	status any
	// meta and template are the workload's own metadata and its pods' spec.
	meta     metav1.ObjectMeta
	template corev1.PodSpec
	// through lists the objects between the Target and its pods.
	through []object
	// revision and revisions are a Deployment's revisions, oldest first.
	revision  string
	revisions []revision
}

type replicaSet struct {
	Name     string   `json:"name"`
	Revision string   `json:"revision"`
	Replicas int32    `json:"replicas"`
	Images   []string `json:"images"`
}

const revisionAnnotation = "deployment.kubernetes.io/revision"

type object struct {
	kind, name string
	uid        types.UID
}

func read(ctx context.Context, c clientset.Interface, t signal.Target) (workload, error) {
	get := metav1.GetOptions{}
	list := metav1.ListOptions{}
	switch t.Kind {
	case "Deployment":
		d, err := c.AppsV1().Deployments(t.Namespace).Get(ctx, t.Name, get)
		if err != nil {
			return workload{}, err
		}
		rs, err := c.AppsV1().ReplicaSets(t.Namespace).List(ctx, list)
		if err != nil {
			return workload{}, err
		}
		w := workload{uid: d.UID, spec: d.Spec, status: d.Status, meta: d.ObjectMeta, template: d.Spec.Template.Spec, revision: d.Annotations[revisionAnnotation]}
		for i := range rs.Items {
			r := &rs.Items[i]
			if !ownedBy(r, d.UID) {
				continue
			}
			w.through = append(w.through, object{"ReplicaSet", r.Name, r.UID})
			var images []string
			for _, c := range r.Spec.Template.Spec.Containers {
				images = append(images, c.Image)
			}
			w.revisions = append(w.revisions, revision{
				replicaSet: replicaSet{r.Name, r.Annotations[revisionAnnotation], r.Status.Replicas, images},
				CreatedAt:  r.CreationTimestamp.UTC(), Annotations: deployInfo(r.ObjectMeta), ConfigMaps: configMaps(r.Spec.Template.Spec),
			})
		}
		slices.SortFunc(w.revisions, func(a, b revision) int {
			x, _ := strconv.Atoi(a.Revision)
			y, _ := strconv.Atoi(b.Revision)
			return x - y
		})
		return w, nil
	case "StatefulSet":
		s, err := c.AppsV1().StatefulSets(t.Namespace).Get(ctx, t.Name, get)
		if err != nil {
			return workload{}, err
		}
		return workload{uid: s.UID, spec: s.Spec, status: s.Status, meta: s.ObjectMeta, template: s.Spec.Template.Spec}, nil
	case "DaemonSet":
		d, err := c.AppsV1().DaemonSets(t.Namespace).Get(ctx, t.Name, get)
		if err != nil {
			return workload{}, err
		}
		return workload{uid: d.UID, spec: d.Spec, status: d.Status, meta: d.ObjectMeta, template: d.Spec.Template.Spec}, nil
	case "Job":
		j, err := c.BatchV1().Jobs(t.Namespace).Get(ctx, t.Name, get)
		if err != nil {
			return workload{}, err
		}
		return workload{uid: j.UID, spec: j.Spec, status: j.Status, meta: j.ObjectMeta, template: j.Spec.Template.Spec}, nil
	case "CronJob":
		cj, err := c.BatchV1().CronJobs(t.Namespace).Get(ctx, t.Name, get)
		if err != nil {
			return workload{}, err
		}
		jobs, err := c.BatchV1().Jobs(t.Namespace).List(ctx, list)
		if err != nil {
			return workload{}, err
		}
		w := workload{uid: cj.UID, spec: cj.Spec, status: cj.Status, meta: cj.ObjectMeta, template: cj.Spec.JobTemplate.Spec.Template.Spec}
		for i := range jobs.Items {
			if ownedBy(&jobs.Items[i], cj.UID) {
				w.through = append(w.through, object{"Job", jobs.Items[i].Name, jobs.Items[i].UID})
			}
		}
		return w, nil
	}
	return workload{}, fmt.Errorf("unsupported kind %q", t.Kind)
}

func ownedBy(o metav1.Object, uids ...types.UID) bool {
	for _, ref := range o.GetOwnerReferences() {
		if slices.Contains(uids, ref.UID) {
			return true
		}
	}
	return false
}

// pods returns the Target's pods: those owned by it or by what it owns.
func (w workload) pods(ctx context.Context, c clientset.Interface, namespace string) ([]corev1.Pod, error) {
	list, err := c.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	uids := []types.UID{w.uid}
	for _, o := range w.through {
		uids = append(uids, o.uid)
	}
	var owned []corev1.Pod
	for i := range list.Items {
		if ownedBy(&list.Items[i], uids...) {
			owned = append(owned, list.Items[i])
		}
	}
	return owned, nil
}

type podState struct {
	Name       string                   `json:"name"`
	Phase      corev1.PodPhase          `json:"phase"`
	Node       string                   `json:"node,omitempty"`
	StartTime  *metav1.Time             `json:"startTime,omitempty"`
	Conditions []corev1.PodCondition    `json:"conditions,omitempty"`
	Containers []corev1.ContainerStatus `json:"containers,omitempty"`
}

func workloadState(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error) {
	if q.Target.Namespace == "" {
		return nodeState(ctx, c, q.Target)
	}
	w, err := read(ctx, c, q.Target)
	if err != nil {
		return nil, err
	}
	pods, err := w.pods(ctx, c, q.Target.Namespace)
	if err != nil {
		return nil, err
	}
	states := make([]podState, 0, len(pods))
	for _, p := range pods {
		states = append(states, podState{
			Name: p.Name, Phase: p.Status.Phase, Node: p.Spec.NodeName, StartTime: p.Status.StartTime,
			Conditions: p.Status.Conditions, Containers: p.Status.ContainerStatuses,
		})
	}
	out := map[string]any{"spec": w.spec, "status": w.status, "pods": states}
	if w.revision != "" {
		sets := make([]replicaSet, len(w.revisions))
		for i, r := range w.revisions {
			sets[i] = r.replicaSet
		}
		out["revision"], out["replicaSets"] = w.revision, sets
	}
	return out, nil
}

type eventRecord struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Kind    string    `json:"kind"`
	Name    string    `json:"name"`
	Count   int32     `json:"count,omitempty"`
}

// events returns events for the Target, what it owns, and its pods, oldest
// first. The pods are today's: events of a deleted pod are left out rather
// than matched by a guessed name.
func events(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error) {
	t := q.Target
	if t.Namespace == "" {
		return clusterEvents(ctx, c, q)
	}
	w, err := read(ctx, c, t)
	if err != nil {
		return nil, err
	}
	pods, err := w.pods(ctx, c, t.Namespace)
	if err != nil {
		return nil, err
	}
	about := map[[2]string]bool{{t.Kind, t.Name}: true}
	for _, o := range w.through {
		about[[2]string{o.kind, o.name}] = true
	}
	for _, p := range pods {
		about[[2]string{"Pod", p.Name}] = true
	}

	list, err := c.CoreV1().Events(t.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return records(list.Items, q.Window, func(o corev1.ObjectReference) bool { return about[[2]string{o.Kind, o.Name}] }), nil
}

// records are the events in w about the objects that about accepts, oldest
// first.
func records(events []corev1.Event, w evidence.Window, about func(corev1.ObjectReference) bool) []eventRecord {
	out := []eventRecord{}
	for i := range events {
		e := &events[i]
		at := eventTime(e)
		if !about(e.InvolvedObject) || at.Before(w.Start) || at.After(w.End) {
			continue
		}
		out = append(out, eventRecord{at, e.Type, e.Reason, e.Message, e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Count})
	}
	slices.SortFunc(out, func(a, b eventRecord) int { return a.Time.Compare(b.Time) })
	return out
}

// eventTime is when e last happened; newer event writers set only EventTime
// and, when it recurs, Series.
func eventTime(e *corev1.Event) time.Time {
	switch {
	case e.Series != nil:
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}
