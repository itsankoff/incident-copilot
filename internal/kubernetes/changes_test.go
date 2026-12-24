package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// run runs the named tool over c for t, with the last hour as its window.
func run(t *testing.T, c *fake.Clientset, name string, target signal.Target) (string, error) {
	t.Helper()
	for _, tl := range Tools(c, []string{"demo"}) {
		if tl.Name() == name {
			raw, err := tl.Run(context.Background(), evidence.Query{Tool: name, Target: target, Window: evidence.Window{Start: t0.Add(-time.Hour), End: t0}})
			return string(raw), err
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

// podSpec references ConfigMaps in each of the ways a pod can.
func podSpec() corev1.PodSpec {
	ref := func(name string) corev1.LocalObjectReference { return corev1.LocalObjectReference{Name: name} }
	return corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init", EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: ref("from-init")}}}}},
		Containers: []corev1.Container{{
			Name: "orders", Image: "orders:v4",
			Env: []corev1.EnvVar{
				{Name: "MODE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: ref("from-key"), Key: "mode"}}},
				{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: ref("a-secret"), Key: "p"}}},
			},
			EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: ref("from-key")}}}, // twice: listed once
		}},
		Volumes: []corev1.Volume{
			{Name: "a", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: ref("from-volume")}}},
			{Name: "b", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: ref("from-projected")}}}}}},
		},
	}
}

func deployed(m metav1.ObjectMeta, revision, cause string, at time.Time) metav1.ObjectMeta {
	m.CreationTimestamp = metav1.NewTime(at)
	m.Annotations = map[string]string{
		"deployment.kubernetes.io/revision": revision, "kubernetes.io/change-cause": cause,
		"app.kubernetes.io/version": "v" + revision, "incident-copilot.dev/commit": "c0ffee" + revision, "team.example/note": "not a deploy annotation",
	}
	return m
}

func TestChangesReturnsRevisionsDeployAnnotationsAndConfigMapNames(t *testing.T) {
	old := rsSpec("orders:v3")
	c := fake.NewClientset(
		&appsv1.Deployment{ObjectMeta: deployed(meta("orders", "dep-1", nil), "4", "deploy v4", t0.Add(-48*time.Hour)),
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: podSpec()}}},
		&appsv1.ReplicaSet{ObjectMeta: deployed(meta("orders-new", "rs-4", owner("Deployment", "orders", "dep-1")), "4", "deploy v4", t0.Add(-5*time.Minute)),
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: podSpec()}}},
		&appsv1.ReplicaSet{ObjectMeta: deployed(meta("orders-old", "rs-3", owner("Deployment", "orders", "dep-1")), "3", "deploy v3", t0.Add(-48*time.Hour)), Spec: old},
		&appsv1.ReplicaSet{ObjectMeta: deployed(meta("other", "rs-9", owner("Deployment", "other", "dep-9")), "9", "not ours", t0), Spec: old},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: "from-key"}, Data: map[string]string{"mode": "CONTENTS"}},
	)
	raw, err := run(t, c, "changes", orders)
	if err != nil {
		t.Fatal(err)
	}
	const names = `["from-init","from-key","from-projected","from-volume"]`
	const v4 = `{"app.kubernetes.io/version":"v4","incident-copilot.dev/commit":"c0ffee4","kubernetes.io/change-cause":"deploy v4"}`
	want := `{"createdAt":"2026-10-19T03:00:00Z","annotations":` + v4 + `,"configMaps":` + names + `,"revision":"4","revisions":[` +
		`{"name":"orders-old","revision":"3","replicas":0,"images":["orders:v3"],"createdAt":"2026-10-19T03:00:00Z","annotations":` + strings.ReplaceAll(strings.ReplaceAll(v4, "v4", "v3"), "ffee4", "ffee3") + `,"configMaps":[]},` +
		`{"name":"orders-new","revision":"4","replicas":0,"images":["orders:v4"],"createdAt":"2026-10-21T02:55:00Z","annotations":` + v4 + `,"configMaps":` + names + `}]}`
	if raw != want {
		t.Errorf("changes =\n%s\nwant\n%s", raw, want)
	}
}

func TestChangesOfAKindWithoutRevisions(t *testing.T) {
	db := signal.Target{Platform: "kubernetes", Location: "ic-target", Namespace: "demo", Kind: "StatefulSet", Name: "db"}
	c := fake.NewClientset(&appsv1.StatefulSet{ObjectMeta: deployed(meta("db", "ss-1", nil), "7", "bump db", t0),
		Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: podSpec()}}})
	raw, err := run(t, c, "changes", db)
	if err != nil || !strings.Contains(raw, "bump db") || !strings.Contains(raw, "from-volume") || strings.Contains(raw, "revisions") {
		t.Errorf("changes = %s, %v", raw, err)
	}
	if _, err := run(t, c, "changes", orders); err == nil {
		t.Error("changes of a Deployment that does not exist: want an error")
	}
}

func TestListWorkloadsListsOneNamespace(t *testing.T) {
	three := int32(3)
	job := func(name string, owners []metav1.OwnerReference) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: meta(name, "j-1", owners), Status: batchv1.JobStatus{Failed: 2}}
	}
	yes := true
	elsewhere := meta("elsewhere", "d-2", nil)
	elsewhere.Namespace = "shop"
	c := fake.NewClientset(
		&appsv1.Deployment{ObjectMeta: meta("orders", "d-1", nil), Spec: appsv1.DeploymentSpec{Replicas: &three}, Status: appsv1.DeploymentStatus{ReadyReplicas: 2}},
		&appsv1.Deployment{ObjectMeta: meta("inventory", "d-3", nil)},
		&appsv1.Deployment{ObjectMeta: elsewhere},
		&appsv1.StatefulSet{ObjectMeta: meta("db", "s-1", nil), Spec: appsv1.StatefulSetSpec{Replicas: &three}, Status: appsv1.StatefulSetStatus{ReadyReplicas: 3}},
		&appsv1.DaemonSet{ObjectMeta: meta("agent", "ds-1", nil), Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 4, NumberReady: 1}},
		&batchv1.CronJob{ObjectMeta: meta("sync", "cj-1", nil), Spec: batchv1.CronJobSpec{Schedule: "@hourly"}},
		job("migrate", nil),
		job("sync-123", []metav1.OwnerReference{{Kind: "CronJob", Name: "sync", UID: "cj-1", Controller: &yes}}),
	)
	raw, err := run(t, c, "list_workloads", signal.Target{Namespace: "demo", Kind: "Namespace", Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	var list []struct{ Kind, Name, Status string }
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range list {
		got = append(got, w.Kind+"/"+w.Name+": "+w.Status)
	}
	want := []string{
		`CronJob/sync: schedule "@hourly", 0 jobs active`, "DaemonSet/agent: 1 of 4 pods ready",
		"Deployment/inventory: 0 of 1 replicas ready", "Deployment/orders: 2 of 3 replicas ready",
		"Job/migrate: 0 active, 0 succeeded, 2 failed", "StatefulSet/db: 3 of 3 replicas ready",
	}
	if !slices.Equal(got, want) {
		t.Errorf("list_workloads =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := run(t, c, "list_workloads", signal.Target{}); err == nil {
		t.Error("no namespace listed every namespace")
	}
}

func TestNodesAndClusterEventsAreReadWithoutANamespace(t *testing.T) {
	clusterEvent := func(name, kind, object, objectNamespace string) *corev1.Event {
		e := event(name, kind, object, t0.Add(-time.Minute))
		e.Namespace, e.InvolvedObject.Namespace = "default", objectNamespace
		return e
	}
	c := fake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Spec: corev1.NodeSpec{Unschedulable: true},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue}}}},
		clusterEvent("worker-pressure", "Node", "worker", ""),
		clusterEvent("other-node", "Node", "worker-2", ""),
		clusterEvent("volume-failed", "PersistentVolume", "pv-1", ""),
		clusterEvent("defaults-own-pod", "Pod", "stranger", "default"),
	)
	node, cluster := signal.Target{Kind: "Node", Name: "worker"}, signal.Target{Kind: "Cluster", Name: "ic-target"}

	if raw, err := run(t, c, "workload_state", node); err != nil || !strings.Contains(raw, "MemoryPressure") || !strings.Contains(raw, `"unschedulable":true`) {
		t.Errorf("node state = %s, %v", raw, err)
	}
	for target, want := range map[signal.Target]string{node: "[worker-pressure]", cluster: "[other-node volume-failed worker-pressure]"} {
		raw, err := run(t, c, "events", target)
		var list []struct{ Message string }
		if err != nil || json.Unmarshal([]byte(raw), &list) != nil {
			t.Fatalf("events = %s, %v", raw, err)
		}
		var got []string
		for _, e := range list {
			got = append(got, e.Message)
		}
		slices.Sort(got)
		if fmt.Sprint(got) != want {
			t.Errorf("events of %s = %v, want %s", target, got, want)
		}
	}
	for _, tool := range []string{"workload_state", "events", "changes"} {
		if raw, err := run(t, c, tool, signal.Target{Kind: "Deployment", Name: "orders"}); err == nil {
			t.Errorf("%s of a Deployment without a namespace = %s, want an error", tool, raw)
		}
	}
}

func TestAToolIsHealthyWhenItCanReadAnAllowlistedNamespace(t *testing.T) {
	c := demoCluster()
	forbid := map[string]bool{} // namespace/resource
	c.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if key := a.GetNamespace() + "/" + a.GetResource().Resource; forbid[key] {
			return true, nil, errors.New(key + " is forbidden")
		}
		return false, nil, nil
	})
	unhealthy := func() map[string]string {
		out := map[string]string{}
		for _, tl := range Tools(c, []string{"gone", "demo"}) {
			if err := tl.Check(context.Background()); err != nil {
				out[tl.Name()] = err.Error()
			}
		}
		return out
	}
	forbid["gone/deployments"], forbid["gone/pods"] = true, true
	if got := unhealthy(); len(got) != 0 {
		t.Errorf("one unreadable namespace took away %v", got)
	}
	all := "[changes events list_workloads workload_state]"
	for resource, want := range map[string]string{
		"deployments": all, "statefulsets": all, "daemonsets": all, "cronjobs": all, "jobs": all,
		"replicasets": "[changes events workload_state]",
		"pods":        "[events workload_state]",
		"events":      "[events]",
	} {
		forbid["demo/"+resource] = true
		got := unhealthy()
		delete(forbid, "demo/"+resource)
		var names []string
		for name, err := range got {
			names = append(names, name)
			if !strings.Contains(err, "demo/"+resource+" is forbidden") {
				t.Errorf("%s without %s: %s", name, resource, err)
			}
		}
		slices.Sort(names)
		if fmt.Sprint(names) != want {
			t.Errorf("without %s, unhealthy = %v, want %s", resource, names, want)
		}
	}
}

func TestTheToolRegistryIsClosedAndUsesOnlyReadVerbs(t *testing.T) {
	c := demoCluster()
	var names []string
	for _, tl := range Tools(c, []string{"demo"}) {
		names = append(names, tl.Name())
		if err := tl.Check(context.Background()); err != nil {
			t.Error(err)
		}
		for _, target := range []signal.Target{orders, {Kind: "Node", Name: "worker"}, {Kind: "Cluster", Name: "x"}} {
			_, _ = tl.Run(context.Background(), evidence.Query{Target: target}) // some are unsupported; the verbs are what counts
		}
	}
	if fmt.Sprint(names) != "[workload_state events changes list_workloads]" {
		t.Errorf("registry = %v: a new tool must be read-only and must not run commands (ADR 0003 D7)", names)
	}
	if len(c.Actions()) == 0 {
		t.Fatal("no reads recorded")
	}
	for _, a := range c.Actions() {
		if !slices.Contains([]string{"get", "list", "watch"}, a.GetVerb()) || a.GetSubresource() != "" ||
			a.GetResource().Resource == "secrets" || a.GetResource().Resource == "configmaps" {
			t.Errorf("%s %s/%s", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
		}
	}
}

// fakeAPI is a Kubernetes API server without a network.
type fakeAPI struct{ sent []string }

func (f *fakeAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	f.sent = append(f.sent, r.Method+" "+r.URL.Path)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
}

func TestTheSensorsClientsCanOnlyRead(t *testing.T) {
	api := &fakeAPI{}
	c, m, err := readClients(&rest.Config{Host: "http://api.invalid", Transport: api})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pods, deps := c.CoreV1().Pods("demo"), appsv1.SchemeGroupVersion.WithResource("deployments")
	get := func(path string) func() error {
		return func() error { return c.CoreV1().RESTClient().Get().AbsPath(path).Do(ctx).Error() }
	}
	for name, do := range map[string]func() error{
		"create": func() error { _, err := pods.Create(ctx, &corev1.Pod{}, metav1.CreateOptions{}); return err },
		"update": func() error {
			_, err := pods.Update(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}, metav1.UpdateOptions{})
			return err
		},
		"patch":             func() error { _, err := pods.Patch(ctx, "p", "", nil, metav1.PatchOptions{}); return err },
		"delete":            func() error { return pods.Delete(ctx, "p", metav1.DeleteOptions{}) },
		"delete collection": func() error { return pods.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}) },
		"evict": func() error {
			return c.CoreV1().RESTClient().Post().AbsPath("/api/v1/namespaces/demo/pods/p/eviction").Do(ctx).Error()
		},
		"exec by GET":     get("/api/v1/namespaces/demo/pods/p/exec"),
		"node proxy":      get("/api/v1/nodes/n/proxy/run"),
		"metadata delete": func() error { return m.Resource(deps).Namespace("demo").Delete(ctx, "orders", metav1.DeleteOptions{}) },
	} {
		if err := do(); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if len(api.sent) != 0 {
		t.Fatalf("writes were sent: %v", api.sent)
	}

	for name, do := range map[string]func() error{
		"get":                     func() error { _, err := pods.Get(ctx, "p", metav1.GetOptions{}); return err },
		"list":                    func() error { _, err := pods.List(ctx, metav1.ListOptions{}); return err },
		"a namespace named proxy": func() error { _, err := c.CoreV1().Pods("proxy").List(ctx, metav1.ListOptions{}); return err },
		"logs":                    get("/api/v1/namespaces/demo/pods/p/log"),
	} {
		if err := do(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(api.sent) != 4 {
		t.Errorf("reads sent = %v", api.sent)
	}
}
