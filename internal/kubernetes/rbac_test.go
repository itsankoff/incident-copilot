package kubernetes

import (
	"os"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const sensorManifest = "../../deploy/sensor/sensor.yaml"

// The Sensor's manifest grants get, list, and watch on named resources, and
// binds them per allowlisted namespace (ADR 0002 D7, ADR 0003 D7).
// TestSensorRBACOnKind asks a real API server the same.
func TestTheSensorsManifestGrantsOnlyScopedReads(t *testing.T) {
	raw, err := os.ReadFile(sensorManifest)
	if err != nil {
		t.Fatal(err)
	}
	type grant struct {
		namespace string // "" when cluster-wide
		role      string
	}
	rules := map[string][]rbacv1.PolicyRule{}
	var grants []grant
	var allowlist []string
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var kind struct{ Kind string }
		parse := func(into any) {
			if err := yaml.Unmarshal([]byte(doc), into); err != nil {
				t.Fatal(err)
			}
		}
		parse(&kind)
		switch kind.Kind {
		case "ClusterRole", "Role":
			var r rbacv1.ClusterRole // a Role has the same fields
			parse(&r)
			rules[r.Name] = r.Rules
		case "ClusterRoleBinding", "RoleBinding":
			var b rbacv1.RoleBinding // so does a ClusterRoleBinding
			parse(&b)
			if kind.Kind == "RoleBinding" && b.Namespace == "" {
				t.Errorf("RoleBinding %s names no namespace", b.Name)
			}
			grants = append(grants, grant{b.Namespace, b.RoleRef.Name})
		case "Deployment":
			var d appsv1.Deployment
			parse(&d)
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				if e.Name == "IC_SENSOR_NAMESPACES" {
					allowlist = strings.Split(e.Value, ",")
				}
			}
		}
	}

	may := map[string][]string{} // namespace, or "" → resources
	for _, g := range grants {
		if len(rules[g.role]) == 0 {
			t.Errorf("a binding names role %q, which the manifest does not define", g.role)
		}
		for _, r := range rules[g.role] {
			if len(r.Verbs) == 0 || slices.ContainsFunc(r.Verbs, func(v string) bool { return v != "get" && v != "list" && v != "watch" }) {
				t.Errorf("role %s has verbs %v", g.role, r.Verbs)
			}
			may[g.namespace] = append(may[g.namespace], r.Resources...)
		}
	}
	namespaced := []string{"cronjobs", "daemonsets", "deployments", "events", "jobs", "pods", "pods/log", "replicasets", "statefulsets"}
	want := map[string][]string{"": {"nodes"}, "default": {"events"}}
	if len(allowlist) == 0 {
		t.Fatal("no IC_SENSOR_NAMESPACES")
	}
	for _, ns := range allowlist {
		want[ns] = namespaced
	}
	for ns, resources := range want {
		if slices.Sort(may[ns]); !slices.Equal(may[ns], resources) {
			t.Errorf("in namespace %q the Sensor may read %v, want %v", ns, may[ns], resources)
		}
		delete(may, ns)
	}
	if len(may) != 0 {
		t.Errorf("grants outside the allowlist: %v", may)
	}
}
