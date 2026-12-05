package helm4

import (
	"bytes"
	"errors"
	"testing"
	"time"

	helm "github.com/krateo-platformops/plumbing/helm"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
)

func TestToReleaseCarriesTimesAsStdlibTime(t *testing.T) {
	deployed := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	deleted := deployed.Add(time.Hour)
	rel := &releasev1.Release{
		Name: "r", Namespace: "ns", Version: 4, Manifest: "m", Config: map[string]any{"a": 1},
		Chart: testChart("c", "1.2.3", nil),
		Info:  &releasev1.Info{Status: releasecommon.StatusUninstalling, LastDeployed: deployed, Deleted: deleted},
		Hooks: []*releasev1.Hook{{Name: "h", Kind: "Job", Path: "templates/h.yaml", Manifest: "hm", Events: []releasev1.HookEvent{"pre-delete"}}, nil},
	}
	got, err := ToRelease(rel)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Updated.Equal(deployed) || !got.Deleted.Equal(deleted) {
		t.Errorf("Updated=%v Deleted=%v, want %v and %v", got.Updated, got.Deleted, deployed, deleted)
	}
	if got.Name != "r" || got.Namespace != "ns" || got.Revision != 4 || got.ChartVersion != "1.2.3" || got.Status != helm.StatusUninstalling || got.Manifest != "m" {
		t.Errorf("unexpected projection: %+v", got)
	}
	if len(got.Hooks) != 1 || got.Hooks[0].Name != "h" || got.Hooks[0].Events[0] != "pre-delete" {
		t.Errorf("hooks = %+v", got.Hooks)
	}
	// A revision never uninstalled keeps a zero Deleted, as helm/v3's projection does.
	rel.Info.Deleted = time.Time{}
	if got, _ := ToRelease(rel); !got.Deleted.IsZero() {
		t.Errorf("Deleted = %v, want zero", got.Deleted)
	}
}

func TestToReleaseRefusesAnUnknownReleaser(t *testing.T) {
	for _, in := range []any{"x", nil, (*releasev1.Release)(nil)} {
		if _, err := ToRelease(in); !errors.Is(err, ErrUnsupportedReleaser) {
			t.Errorf("ToRelease(%T) = %v", in, err)
		}
	}
}

type fakeChartV3 struct{}

func TestChartAPIRefusals(t *testing.T) {
	for name, ch := range map[string]any{
		"another chart API": fakeChartV3{},
		"nil":               nil,
		"no metadata":       &chartv2.Chart{},
		"library chart":     &chartv2.Chart{Metadata: &chartv2.Metadata{APIVersion: "v2", Name: "l", Version: "1", Type: "library"}},
	} {
		err := CheckChart(ch)
		if r, ok := RefusedReason(err); !ok || r != ReasonChartAPIUnsupported || !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := CheckChart(testChart("c", "1", nil)); err != nil {
		t.Errorf("a v2 application chart is refused: %v", err)
	}
	if err := CheckChart(&chartv2.Chart{Metadata: &chartv2.Metadata{APIVersion: "v1", Name: "c", Version: "1"}}); err != nil {
		t.Errorf("an empty chart type means application: %v", err)
	}
}

func TestLoadArchiveRefusesGarbage(t *testing.T) {
	if _, err := LoadArchive(bytes.NewReader([]byte("not a chart"))); err == nil {
		t.Fatal("garbage loaded")
	}
}

func TestRefusedErrorMatching(t *testing.T) {
	err := refuse(ReasonHooksUnproven, "x")
	if !errors.Is(err, ErrRefused) || !errors.Is(err, &RefusedError{Reason: ReasonHooksUnproven}) || errors.Is(err, &RefusedError{Reason: ReasonUninstallingUnproven}) {
		t.Errorf("matching is wrong for %v", err)
	}
}
