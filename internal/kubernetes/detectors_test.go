package kubernetes

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/itsankoff/incident-copilot/internal/sensor"
)

const m = time.Minute

// killed is a pod whose container runs again, restarts times restarted, after
// it last terminated at died for reason.
func killed(name, reason string, died time.Duration, restarts int32) *corev1.Pod {
	return pod(name, []metav1.OwnerReference{toRS}, corev1.ContainerStatus{
		Name: "app", RestartCount: restarts,
		State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(t0.Add(died))}},
	})
}

// waiting is a pod whose container waits for reason.
func waiting(name, reason string) *corev1.Pod {
	return pod(name, []metav1.OwnerReference{toRS}, corev1.ContainerStatus{
		Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
	})
}

// unscheduled is a pod not scheduled for reason since t0+since.
func unscheduled(name, reason string, since time.Duration) *corev1.Pod {
	p := pod(name, []metav1.OwnerReference{toRS}, corev1.ContainerStatus{})
	p.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: reason, LastTransitionTime: metav1.NewTime(t0.Add(since)),
	}}}
	return p
}

// healthy is a pod that runs and never restarted.
func healthy(name string) *corev1.Pod { return running(name, time.Time{}, toRS) }

// rollout creates or replaces Deployment name with the Progressing condition
// status and reason.
func (a *api) rollout(name string, status corev1.ConditionStatus, reason string, owners ...metav1.OwnerReference) {
	a.t.Helper()
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: name, OwnerReferences: owners},
		Status:     appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: status, Reason: reason}}},
	}
	deps := a.pods.AppsV1().Deployments("demo")
	if _, err := deps.Update(context.Background(), d, metav1.UpdateOptions{}); err == nil {
		return
	}
	if _, err := deps.Create(context.Background(), d, metav1.CreateOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *api) stuck()     { a.rollout("orders", corev1.ConditionFalse, "ProgressDeadlineExceeded") }
func (a *api) available() { a.rollout("orders", corev1.ConditionTrue, "NewReplicaSetAvailable") }

func set(p *corev1.Pod) func(*api) { return func(a *api) { a.set(p) } }

func TestDetectorsFireAndResolve(t *testing.T) {
	type step struct {
		at      time.Duration
		change  func(a *api) // applied before the Check, if set
		restart bool         // the Sensor restarts before the Check
		want    []string
	}
	firing := func(since string) []string { return []string{"firing " + ordersTarget + " since " + since} }
	resolved := func(since, until string) []string {
		return []string{"resolved " + ordersTarget + " since " + since + " until " + until}
	}
	for _, tc := range []struct {
		detector, name string
		steps          []step
	}{
		{"OOMKilled", "fires at once and resolves 15 minutes after the last kill", []step{
			{at: 0, change: set(healthy("a"))},
			{at: m, change: set(killed("a", "OOMKilled", m, 1)), want: firing("1m0s")},
			{at: 11 * m, change: set(killed("a", "OOMKilled", 10*m, 2))},
			{at: 25*m - time.Second},
			{at: 25 * m, want: resolved("1m0s", "25m0s")},
			{at: 26 * m},
			{at: 30 * m, change: set(killed("a", "OOMKilled", 30*m, 3)), want: firing("30m0s")},
		}},
		{"OOMKilled", "a kill counts for 15 minutes after its pod is gone", []step{
			{at: 0, change: set(killed("a", "OOMKilled", 0, 1)), want: firing("0s")},
			{at: m, change: func(a *api) { a.remove("a"); a.set(healthy("b")) }},
			{at: 14 * m},
			{at: 15 * m, want: resolved("0s", "15m0s")},
		}},
		{"OOMKilled", "another termination, or no restart yet, does not fire", []step{
			{at: 0, change: func(a *api) { a.set(killed("a", "Error", 0, 1)); a.set(killed("b", "OOMKilled", 0, 0)) }},
		}},
		{"OOMKilled", "a restarted Sensor counts the last 15 minutes only", []step{
			{at: 0, change: set(killed("a", "OOMKilled", 0, 1)), want: firing("0s")},
			{at: 14 * m, restart: true, want: firing("14m0s")},
			{at: 15 * m, want: resolved("14m0s", "15m0s")},
			{at: 16 * m, restart: true},
		}},

		{"StuckRollout", "fires at the deadline and resolves when the new ReplicaSet is available", []step{
			{at: 0, change: func(a *api) { a.rollout("orders", corev1.ConditionTrue, "ReplicaSetUpdated") }},
			{at: 2 * m, change: (*api).stuck, want: firing("2m0s")},
			{at: 20 * m},
			{at: 21 * m, change: func(a *api) { a.rollout("orders", corev1.ConditionTrue, "ReplicaSetUpdated") }},
			{at: 22 * m, change: (*api).available, want: resolved("2m0s", "22m0s")},
			{at: 23 * m},
			{at: 24 * m, change: (*api).stuck, want: firing("24m0s")},
		}},
		{"StuckRollout", "a deleted Deployment is no longer stuck", []step{
			{at: 0, change: (*api).stuck, want: firing("0s")},
			{at: m, change: func(a *api) {
				if err := a.pods.AppsV1().Deployments("demo").Delete(context.Background(), "orders", metav1.DeleteOptions{}); err != nil {
					a.t.Fatal(err)
				}
			}, want: resolved("0s", "1m0s")},
		}},
		{"StuckRollout", "a restarted Sensor", []step{
			{at: 0, change: (*api).stuck, want: firing("0s")},
			{at: 5 * m, restart: true, want: firing("5m0s")},
			{at: 6 * m, change: func(a *api) { a.rollout("orders", corev1.ConditionTrue, "ReplicaSetUpdated") }, restart: true},
			{at: 7 * m, change: (*api).available},
		}},

		{"ImagePullBackOff", "fires after two minutes in either state and resolves after one in neither", []step{
			{at: 0, change: set(waiting("a", "ErrImagePull"))},
			{at: m, change: set(waiting("a", "ImagePullBackOff"))},
			{at: 2*m - time.Second},
			{at: 2 * m, want: firing("2m0s")},
			{at: 9 * m},
			{at: 9*m + 30*time.Second, change: set(healthy("a"))},
			{at: 10*m - time.Second},
			{at: 10 * m, want: resolved("2m0s", "10m0s")},
			{at: 11 * m},
		}},
		{"ImagePullBackOff", "the two minutes start again after a wait for something else", []step{
			{at: 0, change: set(waiting("a", "ErrImagePull"))},
			{at: m, change: set(waiting("a", "ContainerCreating"))},
			{at: 2 * m, change: set(waiting("a", "ErrImagePull"))},
			{at: 4*m - time.Second},
			{at: 4 * m, want: firing("4m0s")},
		}},
		{"ImagePullBackOff", "a restarted Sensor counts the two minutes again", []step{
			{at: 0, change: set(waiting("a", "ErrImagePull"))},
			{at: 2 * m, want: firing("2m0s")},
			{at: 5 * m, restart: true},
			{at: 7 * m, want: firing("7m0s")},
		}},

		{"FailedScheduling", "fires after three minutes and resolves after one with none", []step{
			{at: m, change: set(unscheduled("a", "Unschedulable", 0))},
			{at: 3*m - time.Second},
			{at: 3 * m, want: firing("3m0s")},
			{at: 9 * m},
			{at: 9*m + 30*time.Second, change: set(healthy("a"))},
			{at: 10*m - time.Second},
			{at: 10 * m, want: resolved("3m0s", "10m0s")},
		}},
		{"FailedScheduling", "a replacement pod keeps it firing", []step{
			{at: 3 * m, change: set(unscheduled("a", "Unschedulable", 0)), want: firing("3m0s")},
			{at: 4 * m, change: func(a *api) { a.remove("a"); a.set(unscheduled("b", "Unschedulable", 4*m)) }},
			{at: 6 * m},
		}},
		{"FailedScheduling", "a gated pod is not unschedulable", []step{
			{at: 10 * m, change: set(unscheduled("a", "SchedulingGated", 0))},
		}},
		{"FailedScheduling", "a restarted Sensor", []step{
			{at: 3 * m, change: set(unscheduled("a", "Unschedulable", 0)), want: firing("3m0s")},
			{at: 5 * m, restart: true, want: firing("5m0s")},
			{at: 6 * m, change: set(healthy("a")), restart: true},
			{at: 20 * m},
		}},

		{"CrashLoopBackOff", "a restarted Sensor", []step{
			{at: m, change: set(crashing("a", t0, toRS)), want: firing("1m0s")},
			{at: 5 * m, restart: true, want: firing("5m0s")},
			{at: 6 * m, change: set(healthy("a")), restart: true},
			{at: 20 * m},
		}},
	} {
		t.Run(tc.detector+" "+tc.name, func(t *testing.T) {
			a := ordersAPI(t)
			d := a.only(tc.detector)
			for _, s := range tc.steps {
				if s.change != nil {
					s.change(a)
				}
				if s.restart {
					d = a.only(tc.detector)
				}
				if got := check(t, d, s.at); !same(got, s.want) {
					t.Errorf("at %s: got %q, want %q", s.at, got, s.want)
				}
			}
		})
	}
}

func TestStuckRolloutTargetIsTheTopControllerOwner(t *testing.T) {
	a := newAPI(t, ownerObj("argoproj.io/v1alpha1", "Rollout", "shop"))
	toShop := controller("argoproj.io/v1alpha1", "Rollout", "shop")
	stuck := func(name string) { a.rollout(name, corev1.ConditionFalse, "ProgressDeadlineExceeded", toShop) }
	stuck("web")
	stuck("api")
	d := a.only("StuckRollout")
	if got, want := check(t, d, 0), []string{"firing ic-target/demo/Rollout/shop since 0s"}; !same(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	a.rollout("web", corev1.ConditionTrue, "NewReplicaSetAvailable", toShop)
	if got := check(t, d, m); got != nil {
		t.Errorf("api is still stuck, got %q", got)
	}
	a.rollout("api", corev1.ConditionTrue, "NewReplicaSetAvailable", toShop)
	if got, want := check(t, d, 2*m), []string{"resolved ic-target/demo/Rollout/shop since 0s until 2m0s"}; !same(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// An API that fails says nothing about the workload.
func TestAFailedCheckResolvesNothing(t *testing.T) {
	a := ordersAPI(t)
	a.stuck()
	a.set(unscheduled("a", "Unschedulable", 0))
	rollouts, scheduling := a.only("StuckRollout"), a.only("FailedScheduling")
	check(t, rollouts, 3*m)
	check(t, scheduling, 3*m)

	down := true
	a.pods.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return down, nil, context.DeadlineExceeded
	})
	for name, d := range map[string]sensor.Detector{"StuckRollout": rollouts, "FailedScheduling": scheduling} {
		if sigs, err := d.Check(context.Background(), t0.Add(10*m)); err == nil || sigs != nil {
			t.Errorf("%s: got %v (err %v), want only an error", name, sigs, err)
		}
	}
	down = false
	if got := append(check(t, rollouts, 11*m), check(t, scheduling, 11*m)...); got != nil {
		t.Errorf("after the API is back: got %q, want nothing", got)
	}
}

func TestADisabledDetectorEmitsNothing(t *testing.T) {
	a := ordersAPI(t)
	a.stuck()
	a.set(crashing("crash", t0, toRS))
	a.set(killed("oom", "OOMKilled", 0, 1))
	a.set(waiting("image", "ImagePullBackOff"))
	a.set(unscheduled("pending", "Unschedulable", 0))

	// fired returns the Detectors that fire with those in off turned off.
	fired := func(off ...string) []string {
		ds, err := Detectors(a.pods, a.meta, "ic-target", []string{"demo"}, off)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, at := range []time.Duration{m, 5 * m} {
			for _, d := range ds {
				sigs, err := d.Check(context.Background(), t0.Add(at))
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range sigs {
					names = append(names, s.Name)
				}
			}
		}
		slices.Sort(names)
		return names
	}

	all := slices.Sorted(maps.Keys(severities))
	if got := fired(); !same(got, all) {
		t.Errorf("with none off, %q fired, want %q", got, all)
	}
	for _, name := range all {
		want := slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == name })
		if got := fired(name); !same(got, want) {
			t.Errorf("with %s off, %q fired, want %q", name, got, want)
		}
	}
	if got := fired(all...); got != nil {
		t.Errorf("with every Detector off, %q fired", got)
	}
}

func TestTurningOffAnUnknownDetectorIsAnError(t *testing.T) {
	a := ordersAPI(t)
	_, err := Detectors(a.pods, a.meta, "ic-target", []string{"demo"}, []string{"OOMKiled"})
	if err == nil || !strings.Contains(err.Error(), `"OOMKiled"`) || !strings.Contains(err.Error(), "OOMKilled") {
		t.Errorf("error %v, want one naming the typo and the Detectors", err)
	}
}
