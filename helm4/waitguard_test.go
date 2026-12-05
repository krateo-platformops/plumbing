package helm4

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"
)

// What an action must assign before it can run. Helm 4 fails an empty WaitStrategy at run time
// (`wait strategy not set`), but only on the path that reaches a waiter, and a zero Timeout is
// silently replaced by a 30 s fallback (kube.DefaultStatusWatcherTimeout) that nobody chose. A status
// watcher with no readers waits out the whole timeout on a failed child composition (P1.9), so
// WaitOptions is part of the contract too.
var requiredWaitFields = []string{"WaitStrategy", "WaitOptions", "Timeout"}

// actionConstructors are the Helm constructors whose result is a mutating action.
var actionConstructors = map[string]bool{"NewInstall": true, "NewUpgrade": true, "NewRollback": true, "NewUninstall": true}

// waitGuard walks parsed files and returns how many functions build a Helm action and one violation per
// function that builds one without assigning every requiredWaitFields entry. Test files are skipped by
// the caller.
func waitGuard(files map[string]*ast.File) (built int, violations []string) {
	for fname, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			builds := 0
			assigned := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "action" && actionConstructors[sel.Sel.Name] {
							builds++
						}
					}
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok {
							assigned[sel.Sel.Name] = true
						}
					}
				}
				return true
			})
			if builds == 0 {
				continue
			}
			built += builds
			for _, need := range requiredWaitFields {
				if !assigned[need] {
					violations = append(violations, fname+": "+fn.Name.Name+" builds a Helm action but never assigns "+need)
				}
			}
		}
	}
	sort.Strings(violations)
	return built, violations
}

func parseSources(t *testing.T, src map[string]string) map[string]*ast.File {
	t.Helper()
	fset := token.NewFileSet()
	out := map[string]*ast.File{}
	for name, s := range src {
		f, err := parser.ParseFile(fset, name, s, 0)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = f
	}
	return out
}

// TestWaitGuardDetectsAnActionWithoutAWaitStrategy is the control: on a synthetic source the guard must
// report an action built without WaitStrategy, and stay quiet for one that sets all three.
func TestWaitGuardDetectsAnActionWithoutAWaitStrategy(t *testing.T) {
	bad := parseSources(t, map[string]string{"bad.go": `package p
import "helm.sh/helm/v4/pkg/action"
func a(cfg *action.Configuration) *action.Upgrade {
	u := action.NewUpgrade(cfg)
	u.Timeout = 1
	u.WaitOptions = nil
	return u
}`})
	built, v := waitGuard(bad)
	if built != 1 || len(v) != 1 || !strings.Contains(v[0], "WaitStrategy") {
		t.Fatalf("built=%d violations=%v, want 1 action and a WaitStrategy violation", built, v)
	}
	good := parseSources(t, map[string]string{"good.go": `package p
import "helm.sh/helm/v4/pkg/action"
func a(cfg *action.Configuration) *action.Upgrade {
	u := action.NewUpgrade(cfg)
	u.Timeout, u.WaitStrategy = 1, ""
	u.WaitOptions = nil
	return u
}`})
	if built, v := waitGuard(good); built != 1 || len(v) != 0 {
		t.Fatalf("built=%d violations=%v, want 1 action and none", built, v)
	}
}

// TestEveryActionSetsAWaitStrategy is the source guard over this package: every function that builds
// an install, upgrade, rollback or uninstall action assigns WaitStrategy, WaitOptions and Timeout, and
// exactly five do (install, upgrade, rollback, stuck-state recovery, uninstall), so neither a new path
// that inherits Helm's defaults nor a guard that looks at nothing can pass. It proves assignment, not
// reachability or the value: the behaviour tests show the value.
func TestEveryActionSetsAWaitStrategy(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, pkg := range pkgs {
		for fname, f := range pkg.Files {
			if !strings.HasSuffix(fname, "_test.go") {
				files[fname] = f
			}
		}
	}
	built, violations := waitGuard(files)
	for _, v := range violations {
		t.Error(v)
	}
	if built != 5 {
		t.Fatalf("the guard found %d Helm actions built, want 5 (install, upgrade, rollback, recover, uninstall): it may be looking at nothing, or a path was added or removed", built)
	}
}
