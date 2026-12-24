package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/itsankoff/incident-copilot/internal/audit"
	"github.com/itsankoff/incident-copilot/internal/executor"
)

const changeCause = "kubernetes.io/change-cause"

// writeAPI is a fake Kubernetes API holding orders at generation 7 and revision 4,
// a rollout that broke it. Unlike the plain fake clientset it honours dryRun
// and moves the generation on.
type writeAPI struct {
	t *testing.T
	*fake.Clientset
	writes    int                      // patches that were not dry runs
	onPatch   func()                   // runs just before a patch lands
	onApplied func(*appsv1.Deployment) // the Deployment controller
}

func podTemplate(image, ttl string) corev1.PodTemplateSpec {
	c := corev1.Container{Name: "orders", Image: image, Env: []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "hunter2-" + image}}}
	if ttl != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "ORDER_TTL", Value: ttl})
	}
	return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "orders"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{c}}}
}

func ordersDeployment() *appsv1.Deployment {
	replicas := int32(2)
	m := meta("orders", "dep-1", nil)
	m.Generation = 7
	m.Annotations = map[string]string{revisionAnnotation: "4", changeCause: "pin TTL", "kubectl.kubernetes.io/last-applied-configuration": "{}"}
	return &appsv1.Deployment{ObjectMeta: m,
		Spec:   appsv1.DeploymentSpec{Replicas: &replicas, Template: podTemplate("orders:v4", "15x")},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 7, Replicas: 3, UpdatedReplicas: 1, AvailableReplicas: 2}}
}

func ordersRevision(name, revision, controller string, template corev1.PodTemplateSpec) *appsv1.ReplicaSet {
	yes := true
	template.Labels = map[string]string{"app": "orders", appsv1.DefaultDeploymentUniqueLabelKey: name}
	m := meta(name, "", []metav1.OwnerReference{{Kind: "Deployment", Name: controller, UID: "dep-1", Controller: &yes}})
	if controller != "orders" {
		m.OwnerReferences[0].UID = "dep-9"
	}
	m.Annotations = map[string]string{revisionAnnotation: revision, changeCause: "deploy " + name, "deployment.kubernetes.io/desired-replicas": "2"}
	return &appsv1.ReplicaSet{ObjectMeta: m, Spec: appsv1.ReplicaSetSpec{Template: template}}
}

func newWriteAPI(t *testing.T, edit func(*appsv1.Deployment), revisions ...*appsv1.ReplicaSet) *writeAPI {
	d := ordersDeployment()
	if edit != nil {
		edit(d)
	}
	objects := []runtime.Object{d, ordersRevision("orders-v4", "4", "orders", d.Spec.Template), ordersRevision("payments-v1", "1", "payments", podTemplate("payments:v1", ""))}
	for _, r := range revisions {
		objects = append(objects, r)
	}
	a := &writeAPI{t: t, Clientset: fake.NewClientset(objects...)}
	a.onApplied = func(d *appsv1.Deployment) {
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
	}
	apply := ktesting.ObjectReaction(a.Tracker())
	a.PrependReactor("patch", "deployments", func(act ktesting.Action) (bool, runtime.Object, error) {
		if a.onPatch != nil {
			a.onPatch()
		}
		before := a.orders()
		_, obj, err := apply(act)
		if err != nil {
			return true, nil, err
		}
		after := obj.(*appsv1.Deployment).DeepCopy()
		if !reflect.DeepEqual(before.Spec, after.Spec) {
			after.Generation++
		}
		if len(act.(ktesting.PatchActionImpl).PatchOptions.DryRun) > 0 {
			a.put(before)
			return true, after, nil
		}
		a.writes++
		stored := after.DeepCopy()
		a.onApplied(stored)
		a.put(stored)
		return true, after, nil
	})
	return a
}

var deployments = appsv1.SchemeGroupVersion.WithResource("deployments")

func (a *writeAPI) orders() *appsv1.Deployment {
	a.t.Helper()
	obj, err := a.Tracker().Get(deployments, "demo", "orders")
	if err != nil {
		a.t.Fatal(err)
	}
	return obj.(*appsv1.Deployment).DeepCopy()
}

func (a *writeAPI) put(d *appsv1.Deployment) {
	a.t.Helper()
	if err := a.Tracker().Update(deployments, d, "demo"); err != nil {
		a.t.Fatal(err)
	}
}

func twoRevisionsBack() []*appsv1.ReplicaSet {
	return []*appsv1.ReplicaSet{
		ordersRevision("orders-v2", "2", "orders", podTemplate("orders:v2", "")),
		ordersRevision("orders-v3", "3", "orders", podTemplate("orders:v3", "")),
	}
}

func step(args string) executor.Step {
	return executor.Step{Incident: 7, Plan: "plan-7-1", Action: "rollback_deployment", Target: orders, Args: json.RawMessage(args), TargetVersion: "7"}
}

// steps is an Executor's Steps over a with a real audit chain.
func steps(t *testing.T, a *writeAPI) (s *executor.Steps, chain func() []audit.Entry) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	return executor.NewSteps("ic-target", ExecutorActions(a), log, time.Now), func() []audit.Entry {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := audit.Verify(strings.NewReader(string(b))); err != nil {
			t.Errorf("the Executor's chain does not verify: %v", err)
		}
		var out []audit.Entry
		for line := range strings.Lines(string(b)) {
			var e audit.Entry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatal(err)
			}
			out = append(out, e)
		}
		return out
	}
}

func TestRollbackReturnsToThePreviousRevision(t *testing.T) {
	a := newWriteAPI(t, nil, twoRevisionsBack()...)
	s, chain := steps(t, a)

	got := s.Run(context.Background(), step(`{"revision":3}`))
	if want := (executor.Result{Outcome: executor.Succeeded, TargetVersion: "8"}); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
	d := a.orders()
	if a.writes != 1 || !reflect.DeepEqual(d.Spec.Template, podTemplate("orders:v3", "")) {
		t.Errorf("after %d writes the template is %+v, want v3's without its hash label", a.writes, d.Spec.Template)
	}
	want := map[string]string{revisionAnnotation: "4", changeCause: "deploy orders-v3", "kubectl.kubernetes.io/last-applied-configuration": "{}"}
	if !reflect.DeepEqual(d.Annotations, want) {
		t.Errorf("annotations = %v, want %v", d.Annotations, want)
	}

	entries := chain()
	if len(entries) != 2 || entries[0].Type != "step.intent" || entries[1].Type != "step.result" {
		t.Fatalf("chain = %+v, want an intent and a result", entries)
	}
	for _, e := range entries {
		if e.Incident != 7 || !strings.Contains(string(e.Data), `"plan":"plan-7-1"`) {
			t.Errorf("%s carries Incident %d and data %s", e.Type, e.Incident, e.Data)
		}
	}
	if !strings.Contains(string(entries[1].Data), `"outcome":"succeeded"`) {
		t.Errorf("result entry = %s", entries[1].Data)
	}

	// The same step again names a version the Target no longer has.
	if again := s.Run(context.Background(), step(`{"revision":3}`)); again.Outcome != executor.Aborted || a.writes != 1 {
		t.Errorf("a repeated step gave %+v after %d writes", again, a.writes)
	}
}

func TestStepsThatWriteNothing(t *testing.T) {
	tests := []struct {
		name      string
		edit      func(*appsv1.Deployment)
		revisions []*appsv1.ReplicaSet
		step      func(*executor.Step)
		onPatch   func(*writeAPI)
		outcome   executor.Outcome
		reason    string
	}{
		{name: "an argument outside the schema", step: func(s *executor.Step) { s.Args = json.RawMessage(`{"revision":3,"force":true}`) },
			outcome: executor.Rejected, reason: `"force" is not in the schema`},
		{name: "a revision out of range", step: func(s *executor.Step) { s.Args = json.RawMessage(`{"revision":0}`) },
			outcome: executor.Rejected, reason: "outside 1 to"},
		{name: "no previous revision", revisions: []*appsv1.ReplicaSet{},
			outcome: executor.Aborted, reason: "previous_revision_exists"},
		{name: "a revision of another workload", step: func(s *executor.Step) { s.Args = json.RawMessage(`{"revision":1}`) },
			outcome: executor.Aborted, reason: "revision 1 does not belong to the Target"},
		{name: "two revisions back", step: func(s *executor.Step) { s.Args = json.RawMessage(`{"revision":2}`) },
			outcome: executor.Aborted, reason: "revision_is_one_back: revision 2 is not one back from 4, which is 3"},
		{name: "another Target version", step: func(s *executor.Step) { s.TargetVersion = "6" },
			outcome: executor.Aborted, reason: "Target changed"},
		// Changed since it was approved, so that its preconditions fail too:
		// the reason is the change.
		{name: "another Target version and no previous revision", revisions: []*appsv1.ReplicaSet{}, step: func(s *executor.Step) { s.TargetVersion = "6" },
			outcome: executor.Aborted, reason: "Target changed"},
		{name: "a change between the read and the write", onPatch: func(a *writeAPI) {
			d := a.orders()
			d.Generation = 8
			a.put(d)
		}, outcome: executor.Aborted, reason: "Target changed"},
		{name: "a paused Deployment", edit: func(d *appsv1.Deployment) { d.Spec.Paused = true },
			outcome: executor.Aborted, reason: "paused"},
		{name: "a change the controller has not seen", edit: func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 6 },
			outcome: executor.Aborted, reason: "not processed"},
		{name: "a Target that is gone", step: func(s *executor.Step) { s.Target.Name = "ghost" },
			outcome: executor.Aborted, reason: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.revisions == nil {
				tt.revisions = twoRevisionsBack()
			}
			a := newWriteAPI(t, tt.edit, tt.revisions...)
			if tt.onPatch != nil {
				a.onPatch = func() { tt.onPatch(a) }
			}
			s, chain := steps(t, a)
			st := step(`{"revision":3}`)
			if tt.step != nil {
				tt.step(&st)
			}
			got := s.Run(context.Background(), st)
			if got.Outcome != tt.outcome || !strings.Contains(got.Reason, tt.reason) || got.TargetVersion != "" {
				t.Errorf("result = %+v, want %s: %s", got, tt.outcome, tt.reason)
			}
			if a.writes != 0 {
				t.Errorf("%d writes reached the API", a.writes)
			}
			if entries := chain(); tt.outcome == executor.Aborted && len(entries) != 2 || tt.outcome == executor.Rejected && len(entries) != 0 {
				t.Errorf("chain = %+v", entries)
			}
		})
	}
}

// failingFsync is an audit writer whose fsync fails.
type failingFsync struct{}

func (failingFsync) Append(time.Time, string, int64, any) error {
	return errors.New("fsync: input/output error")
}

func TestAFailingIntentWriteBlocksTheRollback(t *testing.T) {
	a := newWriteAPI(t, nil, twoRevisionsBack()...)
	got := executor.NewSteps("ic-target", ExecutorActions(a), failingFsync{}, time.Now).Run(context.Background(), step(`{"revision":3}`))
	if got.Outcome != executor.Rejected || !strings.Contains(got.Reason, "input/output error") {
		t.Errorf("result = %+v", got)
	}
	if n := len(a.Actions()); n != 0 {
		t.Errorf("%d requests reached the API: %v", n, a.Actions())
	}
}

func TestPreviewShowsTheFieldsThatChangeAndWritesNothing(t *testing.T) {
	a := newWriteAPI(t, nil, twoRevisionsBack()...)
	s, chain := steps(t, a)
	st := step(`{"revision":3}`)
	st.Incident, st.Plan, st.TargetVersion = 0, "", ""
	p, err := s.Preview(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(p)
	// The password differs between the revisions: listed, but not shown.
	want := `{"targetVersion":"7","fields":[` +
		`{"path":"/metadata/annotations/kubernetes.io~1change-cause","before":"pin TTL","after":"deploy orders-v3"},` +
		`{"path":"/spec/template/spec/containers/0/env","before":[{"name":"DB_PASSWORD","value":"[REDACTED]"},{"name":"ORDER_TTL","value":"15x"}],"after":[{"name":"DB_PASSWORD","value":"[REDACTED]"}]},` +
		`{"path":"/spec/template/spec/containers/0/image","before":"orders:v4","after":"orders:v3"}]}`
	if string(got) != want {
		t.Errorf("preview = %s\nwant      %s", got, want)
	}
	if a.writes != 0 || a.orders().Generation != 7 || len(chain()) != 0 {
		t.Errorf("the Preview left %d writes, generation %d, and %d audit entries", a.writes, a.orders().Generation, len(chain()))
	}

	st.Args = json.RawMessage(`{"revision":2}`)
	if _, err := s.Preview(context.Background(), st); err == nil || !strings.Contains(err.Error(), "revision_is_one_back") {
		t.Errorf("Preview of a refused step: %v", err)
	}
}

func TestAChangedSecretIsListedButNotShown(t *testing.T) {
	a := newWriteAPI(t, func(d *appsv1.Deployment) { d.Spec.Template = podTemplate("orders:v4", "") }, twoRevisionsBack()...)
	s, _ := steps(t, a)
	p, err := s.Preview(context.Background(), step(`{"revision":3}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `{"path":"/spec/template/spec/containers/0/env/0/value","before":"[REDACTED]","after":"[REDACTED]"}`) || strings.Contains(string(b), "hunter2") {
		t.Errorf("preview = %s", b)
	}
}

func TestTheRolloutCheck(t *testing.T) {
	tests := []struct {
		name string
		// after changes the Deployment 30 seconds into the check.
		after   func(*appsv1.Deployment)
		outcome executor.Outcome
		reason  string
		took    time.Duration
	}{
		{name: "passes once the rollout completes", outcome: executor.Succeeded, took: 30 * time.Second, after: func(d *appsv1.Deployment) {
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: 8, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
		}},
		{name: "times out", outcome: executor.Failed, took: 5 * time.Minute, after: func(d *appsv1.Deployment) {
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: 8, Replicas: 3, UpdatedReplicas: 1, AvailableReplicas: 2}
		}, reason: "rollout_complete did not pass: context deadline exceeded; last seen: 2 replicas wanted, 1 updated, 2 available, 3 in total"},
		{name: "stops when someone else changes the Target", outcome: executor.Failed, took: 30 * time.Second, after: func(d *appsv1.Deployment) {
			d.Generation = 9
		}, reason: "Target changed during its rollout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newWriteAPI(t, nil, twoRevisionsBack()...)
				a.onApplied = func(*appsv1.Deployment) {} // status still at generation 7
				s, chain := steps(t, a)
				time.AfterFunc(30*time.Second-time.Millisecond, func() {
					d := a.orders()
					tt.after(d)
					a.put(d)
				})
				start := time.Now()
				got := s.Run(context.Background(), step(`{"revision":3}`))
				if got.Outcome != tt.outcome || !strings.Contains(got.Reason, tt.reason) || got.TargetVersion != "8" {
					t.Errorf("result = %+v, want %s: %s", got, tt.outcome, tt.reason)
				}
				if took := time.Since(start); took != tt.took {
					t.Errorf("the check took %s, want %s", took, tt.took)
				}
				if entries := chain(); len(entries) != 2 || !strings.Contains(string(entries[1].Data), `"outcome":"`+string(tt.outcome)+`"`) {
					t.Errorf("chain = %+v", entries)
				}
			})
		})
	}
}

// The Control plane offers an advertised Action only when it equals the
// declaration in its own code.
func TestTheExecutorRunsExactlyTheDeclaredActions(t *testing.T) {
	s, _ := steps(t, newWriteAPI(t, nil))
	if !reflect.DeepEqual(s.Catalog(), Actions()) {
		t.Errorf("catalog = %+v, want %+v", s.Catalog(), Actions())
	}
}

// The Executor's Role grants what a rollback asks of the API and no more.
func TestTheExecutorsRoleGrantsExactlyWhatARollbackUses(t *testing.T) {
	a := newWriteAPI(t, nil, twoRevisionsBack()...)
	s, _ := steps(t, a)
	if _, err := s.Preview(context.Background(), step(`{"revision":3}`)); err != nil {
		t.Fatal(err)
	}
	if got := s.Run(context.Background(), step(`{"revision":3}`)); got.Outcome != executor.Succeeded {
		t.Fatal(got)
	}
	used := map[string]bool{}
	for _, act := range a.Actions() {
		used[act.GetNamespace()+" "+act.GetResource().Resource+" "+act.GetVerb()] = true
	}

	raw, err := os.ReadFile("../../deploy/executor/executor.yaml")
	if err != nil {
		t.Fatal(err)
	}
	granted := map[string]bool{}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var r rbacv1.Role
		if err := yaml.Unmarshal([]byte(doc), &r); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(r.Kind, "Cluster") {
			t.Errorf("%s %s is cluster-wide", r.Kind, r.Name)
		}
		for _, rule := range r.Rules {
			if !slices.Equal(rule.APIGroups, []string{"apps"}) {
				t.Errorf("rule %+v is outside apps", rule)
			}
			for _, res := range rule.Resources {
				for _, verb := range rule.Verbs {
					granted[r.Namespace+" "+res+" "+verb] = true
				}
			}
		}
	}
	if !reflect.DeepEqual(granted, used) {
		t.Errorf("granted %v, used %v", granted, used)
	}
}
