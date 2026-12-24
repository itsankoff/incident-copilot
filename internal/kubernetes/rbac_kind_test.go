//go:build kind

package kubernetes

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// TestSensorRBACOnKind asks ic-target's API server what the Sensor's
// ServiceAccount may do. It needs `make deploy sensor` first; run it with
// `make test-rbac`. It impersonates the ServiceAccount through a plain client,
// without the Sensor's own read-only transport, so only RBAC stands in the
// way. Every write is a server-side dry run.
func TestSensorRBACOnKind(t *testing.T) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: "kind-ic-target"}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:incident-copilot:sensor",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:incident-copilot", "system:authenticated"},
	}
	c, err := clientset.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	list, dry := metav1.ListOptions{}, []string{metav1.DryRunAll}

	allowed := map[string]func() error{
		"list pods in demo":        func() error { _, err := c.CoreV1().Pods("demo").List(ctx, list); return err },
		"list events in demo":      func() error { _, err := c.CoreV1().Events("demo").List(ctx, list); return err },
		"list ReplicaSets in demo": func() error { _, err := c.AppsV1().ReplicaSets("demo").List(ctx, list); return err },
		"list CronJobs in demo":    func() error { _, err := c.BatchV1().CronJobs("demo").List(ctx, list); return err },
		"list nodes":               func() error { _, err := c.CoreV1().Nodes().List(ctx, list); return err },
		"list events in default":   func() error { _, err := c.CoreV1().Events("default").List(ctx, list); return err },
	}
	for name, do := range allowed {
		if err := do(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	forbidden := map[string]func() error{
		"list Secrets in demo":    func() error { _, err := c.CoreV1().Secrets("demo").List(ctx, list); return err },
		"list ConfigMaps in demo": func() error { _, err := c.CoreV1().ConfigMaps("demo").List(ctx, list); return err },
		"get its own Secret": func() error {
			_, err := c.CoreV1().Secrets("incident-copilot").Get(ctx, "any", metav1.GetOptions{})
			return err
		},
		"list pods in kube-system": func() error { _, err := c.CoreV1().Pods("kube-system").List(ctx, list); return err },
		"list pods in default":     func() error { _, err := c.CoreV1().Pods("default").List(ctx, list); return err },
		"list pods in all":         func() error { _, err := c.CoreV1().Pods("").List(ctx, list); return err },
		"list Secrets in all":      func() error { _, err := c.CoreV1().Secrets("").List(ctx, list); return err },
		"list Deployments in all":  func() error { _, err := c.AppsV1().Deployments("").List(ctx, list); return err },
		"create a pod": func() error {
			_, err := c.CoreV1().Pods("demo").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{DryRun: dry})
			return err
		},
		"delete a pod": func() error { return c.CoreV1().Pods("demo").Delete(ctx, "any", metav1.DeleteOptions{DryRun: dry}) },
		"patch Deployment orders": func() error {
			_, err := c.AppsV1().Deployments("demo").Patch(ctx, "orders", types.MergePatchType, []byte(`{}`), metav1.PatchOptions{DryRun: dry})
			return err
		},
		"patch a node": func() error {
			_, err := c.CoreV1().Nodes().Patch(ctx, "ic-target-worker", types.MergePatchType, []byte(`{}`), metav1.PatchOptions{DryRun: dry})
			return err
		},
		"delete the demo namespace": func() error { return c.CoreV1().Namespaces().Delete(ctx, "demo", metav1.DeleteOptions{DryRun: dry}) },
	}
	for name, do := range forbidden {
		if err := do(); !apierrors.IsForbidden(err) {
			t.Errorf("%s: err = %v, want Forbidden", name, err)
		}
	}

	// Everything it may do, from the API server's own list: beyond reads, only
	// the questions about itself that Kubernetes lets every user ask.
	for _, ns := range []string{"demo", "default", "incident-copilot", "kube-system"} {
		review, err := c.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx,
			&authorizationv1.SelfSubjectRulesReview{Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: ns}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range review.Status.ResourceRules {
			reads := !slices.ContainsFunc(r.Verbs, func(v string) bool { return v != "get" && v != "list" && v != "watch" })
			aboutItself := !slices.ContainsFunc(r.Resources, func(s string) bool { return !strings.HasPrefix(s, "selfsubject") })
			if !reads && !aboutItself {
				t.Errorf("in %s it may %v %v", ns, r.Verbs, r.Resources)
			}
			for _, res := range r.Resources {
				if res == "*" || res == "secrets" || res == "configmaps" {
					t.Errorf("in %s it may %v %s", ns, r.Verbs, res)
				}
			}
		}
	}
}
