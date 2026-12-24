package kubernetes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"

	"github.com/itsankoff/incident-copilot/internal/evidence"
)

// deployAnnotations are what a deploy pipeline writes about a rollout. A
// Deployment's controller copies them to each revision's ReplicaSet.
var deployAnnotations = []string{"kubernetes.io/change-cause", "app.kubernetes.io/version", "incident-copilot.dev/commit"}

func deployInfo(o metav1.ObjectMeta) map[string]string {
	out := map[string]string{}
	for _, k := range deployAnnotations {
		if v, ok := o.Annotations[k]; ok {
			out[k] = v
		}
	}
	return out
}

type revision struct {
	replicaSet
	CreatedAt   time.Time         `json:"createdAt"`
	Annotations map[string]string `json:"annotations"`
	ConfigMaps  []string          `json:"configMaps"`
}

type changeHistory struct {
	CreatedAt   time.Time         `json:"createdAt"`
	Annotations map[string]string `json:"annotations"`
	ConfigMaps  []string          `json:"configMaps"` // names only; the Sensor cannot read their contents
	Revision    string            `json:"revision,omitempty"`
	Revisions   []revision        `json:"revisions,omitempty"` // oldest first
}

// changes returns the Target's deploy annotations and the ConfigMaps it
// references, and, for a Deployment, the same for each revision it keeps.
// Other kinds keep no ReplicaSets, so they have no history here.
func changes(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error) {
	w, err := read(ctx, c, q.Target)
	if err != nil {
		return nil, err
	}
	return changeHistory{
		CreatedAt: w.meta.CreationTimestamp.UTC(), Annotations: deployInfo(w.meta), ConfigMaps: configMaps(w.template),
		Revision: w.revision, Revisions: w.revisions,
	}, nil
}

// configMaps returns the names of the ConfigMaps s references, sorted.
func configMaps(s corev1.PodSpec) []string {
	names := []string{}
	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, v := range s.Volumes {
		if v.ConfigMap != nil {
			add(v.ConfigMap.Name)
		}
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.ConfigMap != nil {
					add(src.ConfigMap.Name)
				}
			}
		}
	}
	for _, ct := range slices.Concat(s.InitContainers, s.Containers) {
		for _, e := range ct.EnvFrom {
			if e.ConfigMapRef != nil {
				add(e.ConfigMapRef.Name)
			}
		}
		for _, e := range ct.Env {
			if e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil {
				add(e.ValueFrom.ConfigMapKeyRef.Name)
			}
		}
	}
	slices.Sort(names)
	return names
}

type workloadSummary struct {
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Status    string    `json:"status"`
}

// listWorkloads returns the workloads in the Target's namespace, by kind and
// name, each with a one-line status. A CronJob's Jobs are left out:
// workload_state reads them through the CronJob.
func listWorkloads(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error) {
	ns, all := q.Target.Namespace, metav1.ListOptions{}
	if ns == "" {
		return nil, fmt.Errorf("list_workloads needs a namespace")
	}
	out := []workloadSummary{}
	add := func(kind string, o metav1.ObjectMeta, format string, args ...any) {
		out = append(out, workloadSummary{kind, o.Name, o.CreationTimestamp.UTC(), fmt.Sprintf(format, args...)})
	}
	want := func(replicas *int32) int32 { // unset means 1
		if replicas == nil {
			return 1
		}
		return *replicas
	}

	ds, err := c.AppsV1().Deployments(ns).List(ctx, all)
	if err != nil {
		return nil, err
	}
	for _, d := range ds.Items {
		add("Deployment", d.ObjectMeta, "%d of %d replicas ready", d.Status.ReadyReplicas, want(d.Spec.Replicas))
	}
	ss, err := c.AppsV1().StatefulSets(ns).List(ctx, all)
	if err != nil {
		return nil, err
	}
	for _, s := range ss.Items {
		add("StatefulSet", s.ObjectMeta, "%d of %d replicas ready", s.Status.ReadyReplicas, want(s.Spec.Replicas))
	}
	dms, err := c.AppsV1().DaemonSets(ns).List(ctx, all)
	if err != nil {
		return nil, err
	}
	for _, d := range dms.Items {
		add("DaemonSet", d.ObjectMeta, "%d of %d pods ready", d.Status.NumberReady, d.Status.DesiredNumberScheduled)
	}
	cjs, err := c.BatchV1().CronJobs(ns).List(ctx, all)
	if err != nil {
		return nil, err
	}
	for _, j := range cjs.Items {
		add("CronJob", j.ObjectMeta, "schedule %q, %d jobs active", j.Spec.Schedule, len(j.Status.Active))
	}
	jobs, err := c.BatchV1().Jobs(ns).List(ctx, all)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs.Items {
		if o := metav1.GetControllerOfNoCopy(&j); o != nil && o.Kind == "CronJob" {
			continue
		}
		add("Job", j.ObjectMeta, "%d active, %d succeeded, %d failed", j.Status.Active, j.Status.Succeeded, j.Status.Failed)
	}
	slices.SortFunc(out, func(a, b workloadSummary) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}
