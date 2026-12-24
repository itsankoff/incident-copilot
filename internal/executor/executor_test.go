package executor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The Executor never calls an LLM and has no access to ticketing (ADR 0003
// D1). All three roles are one binary (ADR 0002 D6), so this follows what the
// executor role itself uses: every package runExecutor names in main, and all
// of their dependencies.
func TestTheExecutorReachesNoLLMAndNoTicketing(t *testing.T) {
	const module = "github.com/itsankoff/incident-copilot"
	file, err := parser.ParseFile(token.NewFileSet(), "../../cmd/incident-copilot/main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	imports := map[string]string{} // package name → path
	for _, i := range file.Imports {
		p, _ := strconv.Unquote(i.Path.Value)
		name := path.Base(p)
		if i.Name != nil {
			name = i.Name.Name
		}
		imports[name] = p
	}
	var roots []string
	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok || f.Name.Name != "runExecutor" {
			continue
		}
		ast.Inspect(f.Body, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := s.X.(*ast.Ident); ok && strings.HasPrefix(imports[x.Name], module) {
					roots = append(roots, imports[x.Name])
				}
			}
			return true
		})
	}
	if !slices.Contains(roots, module+"/internal/executor") || !slices.Contains(roots, module+"/internal/kubernetes") {
		t.Fatalf("runExecutor names only %v", roots)
	}

	out, err := exec.Command("go", append([]string{"list", "-deps"}, roots...)...).Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"llm", "openrouter", "github", "localtickets", "controlplane", "store"} {
			if dep == module+"/internal/"+banned {
				t.Errorf("the Executor depends on %s", dep)
			}
		}
	}
}
