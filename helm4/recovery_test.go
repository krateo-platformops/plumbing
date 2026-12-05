package helm4

import (
	"testing"

	helm "github.com/krateo-platformops/plumbing/helm"
)

func TestRecoveryTarget(t *testing.T) {
	d, s, f := helm.StatusDeployed, helm.StatusSuperseded, helm.StatusFailed
	cases := []struct {
		name    string
		pending Revision
		hist    []Revision
		want    int
		wantErr bool
	}{
		{"pending upgrade goes to the last deployed", Revision{3, helm.StatusPendingUpgrade}, []Revision{{1, s}, {2, d}, {3, helm.StatusPendingUpgrade}}, 2, false},
		{"skips failed revisions below", Revision{4, helm.StatusPendingUpgrade}, []Revision{{1, d}, {2, f}, {3, f}, {4, helm.StatusPendingUpgrade}}, 1, false},
		{"pending rollback", Revision{4, helm.StatusPendingRollback}, []Revision{{1, s}, {2, s}, {3, d}, {4, helm.StatusPendingRollback}}, 3, false},
		{"pending install rolls back to itself", Revision{1, helm.StatusPendingInstall}, []Revision{{1, helm.StatusPendingInstall}}, 1, false},
		{"revision above the pending one", Revision{2, helm.StatusPendingUpgrade}, []Revision{{1, d}, {2, helm.StatusPendingUpgrade}, {3, d}}, 0, true},
		{"pending revision missing", Revision{3, helm.StatusPendingUpgrade}, []Revision{{1, d}, {2, d}}, 0, true},
		{"no history", Revision{1, helm.StatusPendingInstall}, nil, 0, true},
	}
	for _, c := range cases {
		got, _, err := RecoveryTarget(c.pending, c.hist)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%s: got %d, %v; want %d, err=%v", c.name, got, err, c.want, c.wantErr)
		}
	}
}
