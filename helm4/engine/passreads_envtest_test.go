//go:build envtest

package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// An unchanged pass lists the release's records once, whatever the number of revisions, and a pass that writes a
// revision reads them again before it does.
func TestEnvtest_AnUnchangedPassReadsTheReleaseOnce(t *testing.T) {
	e := newSkipEnv(t)
	const rel = "once"
	e.install(t, rel)
	for _, v := range []string{"v2", "v3"} {
		if _, err := e.hc.Upgrade(context.Background(), rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3, ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": v}}}); err != nil {
			t.Fatal(err)
		}
	}
	vals := map[string]any{"k": "v3"}
	pass := func(vals map[string]any) (*helmconfig.ReconcileResult, int) {
		t.Helper()
		p := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3, ActionConfig: &helmconfig.ActionConfig{Values: vals}})
		if p.err != nil {
			t.Fatal(p.err)
		}
		n := 0
		for _, r := range p.reqs {
			if r.method == http.MethodGet && strings.HasSuffix(r.path, "/namespaces/default/secrets") {
				n++
			}
		}
		return p.res, n
	}
	pass(vals)
	if res, n := pass(vals); res.Changed || n != 1 {
		t.Errorf("an unchanged pass: Changed = %v, lists of the release's records = %d, want 1", res.Changed, n)
	}
	if res, n := pass(map[string]any{"k": "v4"}); !res.Changed || n < 2 {
		t.Errorf("a pass that writes a revision: Changed = %v, lists = %d, want a second read before the write", res.Changed, n)
	}
}
