package engine

import (
	"bytes"
	"errors"
	"reflect"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
)

// Regression guard: applyUpgradeConfig used to omit TakeOwnership entirely, so a caller's opt-in to
// adopt pre-existing, un-owned resources was silently dropped on every Upgrade — Helm's ownership
// gate (existingResourceConflict -> "invalid ownership metadata") fired despite the opt-in. cdc sets
// UpgradeConfig.TakeOwnership=true on all its upgrade paths precisely to self-heal; it must reach the
// action.
func TestApplyUpgradeConfig_PropagatesTakeOwnership(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	up := &action.Upgrade{}
	if err := c.applyUpgradeConfig(t.Context(), up, "ns", &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{TakeOwnership: true}}); err != nil {
		t.Fatal(err)
	}
	if !up.TakeOwnership {
		t.Fatal("applyUpgradeConfig dropped TakeOwnership=true — Helm's ownership gate will fire despite the opt-in")
	}

	off := &action.Upgrade{}
	if err := c.applyUpgradeConfig(t.Context(), off, "ns", &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{TakeOwnership: false}}); err != nil {
		t.Fatal(err)
	}
	if off.TakeOwnership {
		t.Fatal("applyUpgradeConfig set TakeOwnership when the caller did not request it")
	}
}

// The Install path already honored it; keep both covered so the two apply* functions can't drift.
func TestApplyInstallConfig_PropagatesTakeOwnership(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	in := &action.Install{}
	if err := c.applyInstallConfig(t.Context(), in, "rel", "ns", &helmconfig.InstallConfig{ActionConfig: &helmconfig.ActionConfig{TakeOwnership: true}}); err != nil {
		t.Fatal(err)
	}
	if !in.TakeOwnership {
		t.Fatal("applyInstallConfig dropped TakeOwnership=true")
	}
}

// plumbing#72, and #115 before it: an ActionConfig field that nothing reads is a knob that silently
// does nothing (NoHooks, SkipCRDs, SkipSchemaValidation and Verify were four of them). Every field
// must reach helm's action.Install and action.Upgrade, unless it is listed below with where else it
// is consumed. A new field fails here until it is wired or listed.
func TestEveryActionConfigFieldReachesTheHelmAction(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	consumedElsewhere := map[string]string{
		"ChartName": "the chart getter's repo (buildGetterOpts)",
		"Values":    "passed to RunWithContext, and to validateValuesSchema",
		"Verbose":   "the action config's kube client logging (newActionConfig)",
		"LogWriter": "the action config's kube client logging (newActionConfig)",
		"Verify":    "the chart getter's provenance check (buildGetterOpts -> getter.WithVerify); helm's own Verify acts only in LocateChart, which plumbing never calls",
		"Keyring":   "the chart getter's provenance check, with Verify",
		"Digest":    "the chart getter's digest pin (buildGetterOpts -> getter.WithDigest); helm's own Install/Upgrade has no digest",
	}
	installOnly := map[string]string{
		"Replace":     "action.Upgrade has no Replace",
		"IncludeCRDs": "action.Upgrade has no IncludeCRDs",
	}
	samples := map[string]any{
		"Timeout":      time.Hour,
		"DryRun":       helmconfig.DryRunServer,
		"PostRenderer": nopPostRenderer{},
		"Labels":       map[string]string{"k": "v"},
		"Values":       map[string]any{"k": "v"},
	}
	typ := reflect.TypeOf(helmconfig.ActionConfig{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if _, ok := consumedElsewhere[f.Name]; ok {
			continue
		}
		if f.Name == "Force" { // refused, never dropped: TestForceAndRecreateAreRefused
			continue
		}
		cfg := helmconfig.ActionConfig{}
		v := reflect.ValueOf(&cfg).Elem().Field(i)
		switch {
		case samples[f.Name] != nil:
			v.Set(reflect.ValueOf(samples[f.Name]))
		case v.Kind() == reflect.Bool:
			v.SetBool(true)
		case v.Kind() == reflect.String:
			v.SetString("x")
		default:
			t.Fatalf("ActionConfig.%s (%s) has no sample value: add one so the field is checked", f.Name, f.Type)
		}

		in, inBase := &action.Install{}, &action.Install{}
		if err := c.applyInstallConfig(t.Context(), in, "r", "ns", &helmconfig.InstallConfig{ActionConfig: &cfg}); err != nil {
			t.Fatal(err)
		}
		if err := c.applyInstallConfig(t.Context(), inBase, "r", "ns", &helmconfig.InstallConfig{ActionConfig: &helmconfig.ActionConfig{}}); err != nil {
			t.Fatal(err)
		}
		if reflect.DeepEqual(in, inBase) {
			t.Errorf("ActionConfig.%s set changes nothing on action.Install: it is silently ignored", f.Name)
		}
		if _, ok := installOnly[f.Name]; ok {
			continue
		}
		up, upBase := &action.Upgrade{}, &action.Upgrade{}
		if err := c.applyUpgradeConfig(t.Context(), up, "ns", &helmconfig.UpgradeConfig{ActionConfig: &cfg}); err != nil {
			t.Fatal(err)
		}
		if err := c.applyUpgradeConfig(t.Context(), upBase, "ns", &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{}}); err != nil {
			t.Fatal(err)
		}
		if reflect.DeepEqual(up, upBase) {
			t.Errorf("ActionConfig.%s set changes nothing on action.Upgrade: it is silently ignored", f.Name)
		}
	}
}

type nopPostRenderer struct{}

func (nopPostRenderer) Run(b *bytes.Buffer) (*bytes.Buffer, error) { return b, nil }

// The three skips, each way, on both actions.
func TestApplyConfig_PropagatesTheSkipSwitches(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	for _, on := range []bool{true, false} {
		cfg := &helmconfig.ActionConfig{NoHooks: on, SkipCRDs: on, SkipSchemaValidation: on}
		in := &action.Install{}
		if err := c.applyInstallConfig(t.Context(), in, "r", "ns", &helmconfig.InstallConfig{ActionConfig: cfg}); err != nil {
			t.Fatal(err)
		}
		if in.DisableHooks != on || in.SkipCRDs != on || in.SkipSchemaValidation != on {
			t.Errorf("install, switches %v: DisableHooks=%v SkipCRDs=%v SkipSchemaValidation=%v", on, in.DisableHooks, in.SkipCRDs, in.SkipSchemaValidation)
		}
		up := &action.Upgrade{}
		if err := c.applyUpgradeConfig(t.Context(), up, "ns", &helmconfig.UpgradeConfig{ActionConfig: cfg}); err != nil {
			t.Fatal(err)
		}
		if up.DisableHooks != on || up.SkipCRDs != on || up.SkipSchemaValidation != on {
			t.Errorf("upgrade, switches %v: DisableHooks=%v SkipCRDs=%v SkipSchemaValidation=%v", on, up.DisableHooks, up.SkipCRDs, up.SkipSchemaValidation)
		}
	}
}

// Verify and Keyring reach the chart getter, where provenance is checked (plumbing#72); without
// Verify, no verification is asked for.
func TestBuildGetterOpts_CarriesVerifyAndKeyring(t *testing.T) {
	apply := func(cfg *helmconfig.ActionConfig) getter.GetOptions {
		var o getter.GetOptions
		for _, opt := range (&client{}).buildGetterOpts(cfg) {
			_ = opt(&o)
		}
		return o
	}
	if o := apply(&helmconfig.ActionConfig{Verify: true, Keyring: "/keys/pubring.gpg"}); !o.Verify || o.Keyring != "/keys/pubring.gpg" {
		t.Errorf("Verify with a keyring: getter options Verify=%v Keyring=%q", o.Verify, o.Keyring)
	}
	if o := apply(&helmconfig.ActionConfig{Verify: true}); !o.Verify || o.Keyring != "" {
		t.Errorf("Verify without a keyring must still ask for verification, so the getter refuses: Verify=%v", o.Verify)
	}
	if o := apply(&helmconfig.ActionConfig{Keyring: "/keys/pubring.gpg"}); o.Verify {
		t.Error("a keyring without Verify asked for verification")
	}
}

// What server-side apply and Helm 4 cannot do is refused by name, before anything is written.
func TestForceAndRecreateAreRefused(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	forced := &helmconfig.ActionConfig{Force: true}
	for name, tc := range map[string]struct {
		err  error
		want helm4.Reason
	}{
		"install":           {c.applyInstallConfig(t.Context(), &action.Install{}, "r", "ns", &helmconfig.InstallConfig{ActionConfig: forced}), helm4.ReasonForceUnsupported},
		"upgrade":           {c.applyUpgradeConfig(t.Context(), &action.Upgrade{}, "ns", &helmconfig.UpgradeConfig{ActionConfig: forced}), helm4.ReasonForceUnsupported},
		"rollback":          {c.applyRollbackConfig(t.Context(), &action.Rollback{}, &helmconfig.RollbackConfig{Force: true}), helm4.ReasonForceUnsupported},
		"rollback recreate": {c.applyRollbackConfig(t.Context(), &action.Rollback{}, &helmconfig.RollbackConfig{Recreate: true}), helm4.ReasonRecreateUnsupported},
	} {
		if r, ok := helm4.RefusedReason(tc.err); !ok || r != tc.want {
			t.Errorf("%s: %v, want the refusal %s", name, tc.err, tc.want)
		}
	}
}

// An operation without a time limit is refused, except a dry run, which waits for nothing.
func TestATimeLimitIsRequired(t *testing.T) {
	c := confClient(t)
	if err := c.applyUpgradeConfig(t.Context(), &action.Upgrade{}, "ns", &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{}}); !errors.Is(err, helm4.ErrTimeoutRequired) {
		t.Errorf("no timeout: %v", err)
	}
	if err := c.applyUpgradeConfig(t.Context(), &action.Upgrade{}, "ns", &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{DryRun: helmconfig.DryRunServer}}); err != nil {
		t.Errorf("a dry run: %v", err)
	}
}

// Every action applies on the server, under force, whatever Helm's defaults are, and waits as asked.
func TestEveryActionIsEnforced(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	for wait, want := range map[bool]kube.WaitStrategy{true: kube.StatusWatcherStrategy, false: kube.HookOnlyStrategy} {
		in, up, rb, un := &action.Install{}, &action.Upgrade{}, &action.Rollback{}, &action.Uninstall{}
		cfg := &helmconfig.ActionConfig{Wait: wait}
		if err := errors.Join(c.applyInstallConfig(t.Context(), in, "r", "ns", &helmconfig.InstallConfig{ActionConfig: cfg}),
			c.applyUpgradeConfig(t.Context(), up, "ns", &helmconfig.UpgradeConfig{ActionConfig: cfg}),
			c.applyRollbackConfig(t.Context(), rb, &helmconfig.RollbackConfig{Wait: wait}),
			c.applyUninstallConfig(t.Context(), un, &helmconfig.UninstallConfig{Wait: wait})); err != nil {
			t.Fatal(err)
		}
		if !in.ServerSideApply || up.ServerSideApply != "true" || rb.ServerSideApply != "true" || !in.ForceConflicts || !up.ForceConflicts || !rb.ForceConflicts {
			t.Errorf("server-side apply with force is not set on every action: %v %q %q, %v %v %v", in.ServerSideApply, up.ServerSideApply, rb.ServerSideApply, in.ForceConflicts, up.ForceConflicts, rb.ForceConflicts)
		}
		if in.WaitStrategy != want || up.WaitStrategy != want || rb.WaitStrategy != want || un.WaitStrategy != kube.HookOnlyStrategy {
			t.Errorf("wait %v: %q %q %q %q", wait, in.WaitStrategy, up.WaitStrategy, rb.WaitStrategy, un.WaitStrategy)
		}
	}
}
