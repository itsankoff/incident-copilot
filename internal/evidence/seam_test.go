package evidence

import (
	"os/exec"
	"strings"
	"testing"
)

// The core never imports a platform package (ADR 0002 D6). Only main wires
// one in, and only the platform package itself may reach client libraries.
func TestOnlyMainImportsThePlatformPackage(t *testing.T) {
	const module = "github.com/itsankoff/incident-copilot"
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Deps " "}}`, module+"/...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	checked := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg, deps, _ := strings.Cut(line, " ")
		if pkg == module+"/cmd/incident-copilot" || pkg == module+"/internal/kubernetes" || pkg == module+"/internal/openrouter" {
			continue
		}
		checked++
		for _, dep := range strings.Fields(deps) {
			// The same holds for the LLM provider package (arch-diagram: LLM provider).
			if dep == module+"/internal/kubernetes" || dep == module+"/internal/openrouter" || strings.HasPrefix(dep, "k8s.io/") {
				t.Errorf("%s depends on %s", pkg, dep)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("checked only %d packages", checked)
	}
}

// No role can run a command: nothing in the binary imports a way to (ADR 0003
// D7). client-go's own use of os/exec, for kubeconfig credential plugins, is
// not ours and is not reached in a cluster.
func TestTheBinaryHasNoShell(t *testing.T) {
	const module = "github.com/itsankoff/incident-copilot"
	out, err := exec.Command("go", "list", "-deps", "-f", `{{.ImportPath}} {{join .Imports " "}}`, module+"/cmd/incident-copilot").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	checked := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg, imports, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(pkg, module) {
			continue
		}
		checked++
		for _, imp := range strings.Fields(imports) {
			if imp == "os/exec" || imp == "k8s.io/client-go/tools/remotecommand" {
				t.Errorf("%s imports %s", pkg, imp)
			}
		}
	}
	if checked < 5 {
		t.Fatalf("checked only %d packages", checked)
	}
}
