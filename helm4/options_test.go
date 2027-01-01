package helm4

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/client-go/rest"
)

func resetFieldManager(t *testing.T) {
	t.Helper()
	fieldManagerMu.Lock()
	claimedManager, kube.ManagedFieldsManager = "", ""
	fieldManagerMu.Unlock()
	t.Cleanup(func() {
		fieldManagerMu.Lock()
		claimedManager, kube.ManagedFieldsManager = "", ""
		fieldManagerMu.Unlock()
	})
}

func TestFieldManagerIsRequired(t *testing.T) {
	resetFieldManager(t)
	for _, opts := range [][]Option{nil, {WithFieldManager("")}, {WithFieldManager("   ")}} {
		if _, err := NewClient(&rest.Config{Host: "http://127.0.0.1:1"}, opts...); !errors.Is(err, ErrFieldManagerRequired) {
			t.Errorf("NewClient(%d opts) = %v, want ErrFieldManagerRequired", len(opts), err)
		}
	}
	if kube.ManagedFieldsManager != "" {
		t.Errorf("a refused client set Helm's manager to %q", kube.ManagedFieldsManager)
	}
}

func TestDefaults(t *testing.T) {
	resetFieldManager(t)
	c, err := NewClient(&rest.Config{Host: "http://127.0.0.1:1"}, WithFieldManager("krateo-x"))
	if err != nil {
		t.Fatal(err)
	}
	if c.forceConflicts {
		t.Error("force-conflicts defaults to false: a new caller must not silently take ownership")
	}
	if c.validation != FieldValidationStrict {
		t.Errorf("field validation defaults to %q, want Strict", c.validation)
	}
	if c.cache != nil {
		t.Error("the discovery cache is opt-in")
	}
	if kube.ManagedFieldsManager != "krateo-x" || c.FieldManager() != "krateo-x" {
		t.Errorf("Helm's manager = %q", kube.ManagedFieldsManager)
	}
}

func TestOptions(t *testing.T) {
	resetFieldManager(t)
	c, err := NewClient(&rest.Config{Host: "http://127.0.0.1:1"},
		WithFieldManager("m"), WithForceConflicts(true), WithFieldValidation(FieldValidationWarn), WithDiscoveryCache())
	if err != nil {
		t.Fatal(err)
	}
	if !c.forceConflicts || c.validation != FieldValidationWarn || c.cache == nil {
		t.Errorf("options not applied: %+v", c)
	}
	if _, err := NewClient(&rest.Config{Host: "http://127.0.0.1:1"}, WithFieldManager("m"), WithFieldValidation("Loose")); !errors.Is(err, ErrInvalidFieldValidation) {
		t.Errorf("an unknown validation: %v", err)
	}
}

func TestOneFieldManagerPerProcess(t *testing.T) {
	resetFieldManager(t)
	cfg := &rest.Config{Host: "http://127.0.0.1:1"}
	if _, err := NewClient(cfg, WithFieldManager("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := NewClient(cfg, WithFieldManager("a")); err != nil {
		t.Errorf("the same manager twice is fine: %v", err)
	}
	if _, err := NewClient(cfg, WithFieldManager("b")); !errors.Is(err, ErrFieldManagerConflict) {
		t.Errorf("a second manager: %v", err)
	}
	if kube.ManagedFieldsManager != "a" {
		t.Errorf("a refused client changed Helm's manager to %q", kube.ManagedFieldsManager)
	}
}

func TestDiscoveryCacheIsOptIn(t *testing.T) {
	cfg := &rest.Config{Host: "http://127.0.0.1:1"}
	off := &restClientGetter{namespace: "ns", rest: cfg}
	a, _ := off.ToDiscoveryClient()
	b, _ := off.ToDiscoveryClient()
	if a == b {
		t.Error("without WithDiscoveryCache every call builds a new client")
	}
	on := &restClientGetter{namespace: "ns", rest: cfg, cache: &discoveryCache{}}
	c, _ := on.ToDiscoveryClient()
	d, _ := on.ToDiscoveryClient()
	if c != d {
		t.Error("with WithDiscoveryCache the discovery client is shared")
	}
	ns, _, err := on.ToRawKubeConfigLoader().Namespace()
	if err != nil || ns != "ns" {
		t.Errorf("namespace = %q, %v", ns, err)
	}
}

type captureHandler struct{ n *int }

func (h captureHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (h captureHandler) Handle(context.Context, slog.Record) error { *h.n++; return nil }
func (h captureHandler) WithAttrs([]slog.Attr) slog.Handler        { return h }
func (h captureHandler) WithGroup(string) slog.Handler             { return h }

// TestSetLoggerReachesHelm: the handler given to SetLogger (or WithLogHandler) is the one Helm's
// configuration logs through, and nil restores slog's default.
func TestSetLoggerReachesHelm(t *testing.T) {
	resetFieldManager(t)
	n := 0
	h := captureHandler{&n}
	c, err := NewClient(&rest.Config{Host: "http://127.0.0.1:1"}, WithFieldManager("m"), WithLogHandler(h))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := c.newConfig(context.Background(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Logger().Debug("probe")
	if n != 1 {
		t.Fatalf("handler saw %d records, want 1", n)
	}
	c.SetLogger(nil)
	cfg, _, _ = c.newConfig(context.Background(), "ns")
	cfg.Logger().Debug("probe")
	if n != 1 {
		t.Errorf("after SetLogger(nil) the handler still received records (%d)", n)
	}
}
