package helm4

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
)

func testClient(force bool) *Client {
	return &Client{fieldManager: "krateo-test", forceConflicts: force, validation: FieldValidationStrict}
}

// TestEveryMutatingPathSetsServerSideApplyExplicitly inspects the action configuration of each
// mutating path. Helm 4's defaults are NOT what is checked: NewUpgrade and NewRollback default to
// "auto", which keeps a Helm-3-installed release on client-side apply. Install, upgrade, rollback and
// stuck-state recovery must each say "true" themselves.
func TestEveryMutatingPathSetsServerSideApplyExplicitly(t *testing.T) {
	for _, force := range []bool{false, true} {
		c := testClient(force)
		cfg := action.NewConfiguration()

		in, err := c.installAction(context.Background(), cfg, "r", InstallConfig{Namespace: "ns", Timeout: DefaultOperationTimeout, Wait: WaitHookOnly})
		if err != nil {
			t.Fatal(err)
		}
		up, err := c.upgradeAction(context.Background(), cfg, UpgradeConfig{Namespace: "ns", Timeout: DefaultOperationTimeout, Wait: WaitHookOnly})
		if err != nil {
			t.Fatal(err)
		}
		rb, err := c.rollbackAction(context.Background(), cfg, RollbackConfig{Namespace: "ns", Timeout: DefaultOperationTimeout, Wait: WaitHookOnly, Revision: 2})
		if err != nil {
			t.Fatal(err)
		}
		rc, err := c.recoverAction(context.Background(), cfg, 2, RecoverConfig{Namespace: "ns", Timeout: DefaultOperationTimeout, Wait: WaitHookOnly})
		if err != nil {
			t.Fatal(err)
		}
		if !in.ServerSideApply {
			t.Errorf("install: ServerSideApply = false")
		}
		for name, got := range map[string]string{"upgrade": up.ServerSideApply, "rollback": rb.ServerSideApply, "recover": rc.ServerSideApply} {
			if got != "true" {
				t.Errorf("%s: ServerSideApply = %q, want the explicit \"true\" (Helm's default is \"auto\")", name, got)
			}
		}
		for name, got := range map[string]bool{"install": in.ForceConflicts, "upgrade": up.ForceConflicts, "rollback": rb.ForceConflicts, "recover": rc.ForceConflicts} {
			if got != force {
				t.Errorf("%s: ForceConflicts = %v, want the client's %v", name, got, force)
			}
		}
		if in.ForceReplace || up.ForceReplace || rb.ForceReplace || rc.ForceReplace {
			t.Errorf("force-replace is incompatible with server-side apply and must stay off")
		}
		if in.DisableHooks || up.DisableHooks || rb.DisableHooks || rc.DisableHooks {
			t.Errorf("hooks are refused, never silently disabled")
		}
	}
}

// TestHelm4DefaultsAreNotWhatWeRelyOn documents WHY the explicit assignment matters: it fails the day
// Helm changes a default, and shows the checked paths are not passing by inheritance.
func TestHelm4DefaultsAreNotWhatWeRelyOn(t *testing.T) {
	cfg := action.NewConfiguration()
	if got := action.NewUpgrade(cfg).ServerSideApply; got != "auto" {
		t.Fatalf("Helm's NewUpgrade default is %q; the premise of the explicit setting changed", got)
	}
	if got := action.NewRollback(cfg).ServerSideApply; got != "auto" {
		t.Fatalf("Helm's NewRollback default is %q; the premise of the explicit setting changed", got)
	}
}

func TestWaitStrategyIsMandatory(t *testing.T) {
	c := testClient(false)
	cfg := action.NewConfiguration()
	if _, err := c.installAction(context.Background(), cfg, "r", InstallConfig{Namespace: "ns"}); !errors.Is(err, ErrWaitStrategyRequired) {
		t.Errorf("install without Wait: %v", err)
	}
	if _, err := c.upgradeAction(context.Background(), cfg, UpgradeConfig{Namespace: "ns"}); !errors.Is(err, ErrWaitStrategyRequired) {
		t.Errorf("upgrade without Wait: %v", err)
	}
	if _, err := c.rollbackAction(context.Background(), cfg, RollbackConfig{Namespace: "ns"}); !errors.Is(err, ErrWaitStrategyRequired) {
		t.Errorf("rollback without Wait: %v", err)
	}
	if _, err := c.recoverAction(context.Background(), cfg, 1, RecoverConfig{Namespace: "ns"}); !errors.Is(err, ErrWaitStrategyRequired) {
		t.Errorf("recover without Wait: %v", err)
	}
	if _, err := c.upgradeAction(context.Background(), cfg, UpgradeConfig{Namespace: "ns", Wait: "bogus"}); !errors.Is(err, ErrWaitStrategyRequired) {
		t.Errorf("an unknown strategy must be refused: %v", err)
	}
	a, err := c.upgradeAction(context.Background(), cfg, UpgradeConfig{Namespace: "ns", Timeout: DefaultOperationTimeout, Wait: WaitStatusWatcher})
	if err != nil || a.WaitStrategy != kube.StatusWatcherStrategy {
		t.Errorf("WaitStatusWatcher: %v %v", a, err)
	}
}

// TestNoActionIsBuiltOutsideTheBuilders is a source guard. It cannot prove reachability, only that
// every function in this package that constructs an install, upgrade or rollback action also assigns
// ServerSideApply in that same function, so a new path cannot be added inheriting Helm's default. The
// behaviour tests above and the envtest ones are what show the value is right; this shows no path
// escapes them by being built elsewhere.
func TestNoActionIsBuiltOutsideTheBuilders(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	for _, pkg := range files {
		for fname, f := range pkg.Files {
			if strings.HasSuffix(fname, "_test.go") {
				continue
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				builds, sets := false, false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CallExpr:
						if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
							if id, ok := sel.X.(*ast.Ident); ok && id.Name == "action" {
								switch sel.Sel.Name {
								case "NewInstall", "NewUpgrade", "NewRollback":
									builds = true
								}
							}
						}
					case *ast.AssignStmt:
						for _, l := range x.Lhs {
							if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "ServerSideApply" {
								sets = true
							}
						}
					}
					return true
				})
				if builds {
					built++
					if !sets {
						t.Errorf("%s: %s builds a Helm action but never assigns ServerSideApply: it would inherit Helm's default", fname, fn.Name.Name)
					}
				}
			}
		}
	}
	if built != 4 {
		t.Fatalf("the guard found %d functions building an action, want 4 (install, upgrade, rollback, recover): it may be looking at nothing, or a path was added", built)
	}
}
