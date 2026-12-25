package engine

import (
	"reflect"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/action"
)

// A setting nobody reads looks like one that works. So every field of every config is honoured, or
// refused, or named here with the place that reads it. A field added to a config fails this test until
// one of the three is true.
//
// The fields of ActionConfig have a test of their own: TestEveryActionConfigFieldReachesTheHelmAction.
func TestEveryConfigFieldIsHonouredOrRefused(t *testing.T) {
	c := confClient(t)
	c.defaultTimeout = time.Minute
	ctx := t.Context()
	for _, tc := range []struct {
		config any
		// apply returns the Helm action the config was applied to, or the refusal.
		apply     func(cfg any) (any, error)
		elsewhere map[string]string
	}{
		{
			config: helmconfig.InstallConfig{},
			apply: func(cfg any) (any, error) {
				a, in := &action.Install{}, cfg.(helmconfig.InstallConfig)
				in.ActionConfig = &helmconfig.ActionConfig{}
				return a, c.applyInstallConfig(ctx, a, "r", "ns", &in)
			},
			elsewhere: map[string]string{
				"ActionConfig": "its own test",
				"Namespace":    "Install: the namespace of the action's configuration",
				"RestConfig":   "Install: the rest config of the action's configuration",
				"MaxHistory":   "install: the limit of the release storage",
				"RetryFailed":  "Install: refused, TestWhatTheEngineCannotDoYetIsRefused",
			},
		},
		{
			config: helmconfig.UpgradeConfig{},
			apply: func(cfg any) (any, error) {
				a, up := &action.Upgrade{}, cfg.(helmconfig.UpgradeConfig)
				up.ActionConfig = &helmconfig.ActionConfig{}
				return a, c.applyUpgradeConfig(ctx, a, "ns", &up)
			},
			elsewhere: map[string]string{
				"ActionConfig":           "its own test",
				"BeforeRevision":         "a setting of Reconcile, which is refused",
				"HoldDesiredStateChange": "a setting of Reconcile, which is refused",
				"CollectReads":           "a setting of Reconcile, which is refused",
				"WriteNothing":           "a setting of Reconcile, which is refused",
				"ContentAnnotations":     "contentKeysOf: the verdicts",
				"ContentLabels":          "contentKeysOf: the verdicts",
			},
		},
		{
			config: helmconfig.RollbackConfig{},
			apply: func(cfg any) (any, error) {
				a, rb := &action.Rollback{}, cfg.(helmconfig.RollbackConfig)
				return a, c.applyRollbackConfig(ctx, a, &rb)
			},
			elsewhere: map[string]string{
				"ContentAnnotations": "rollbackContentKeysOf: the verdicts",
				"ContentLabels":      "rollbackContentKeysOf: the verdicts",
				"LeaveOutUnserved":   "Rollback: leaveOutUnserved",
			},
		},
		{
			config: helmconfig.UninstallConfig{},
			apply: func(cfg any) (any, error) {
				a, un := &action.Uninstall{}, cfg.(helmconfig.UninstallConfig)
				return a, c.applyUninstallConfig(ctx, a, &un)
			},
			elsewhere: map[string]string{"Wait": "Uninstall: the recorder's waiter"},
		},
		{
			config: helmconfig.GetConfig{},
			apply: func(cfg any) (any, error) {
				a, get := &action.Get{}, cfg.(helmconfig.GetConfig)
				applyGetConfig(a, &get)
				return a, nil
			},
			elsewhere: map[string]string{"Namespace": "GetRelease: the namespace of the action's configuration"},
		},
		{
			config:    helmconfig.HistoryConfig{},
			elsewhere: map[string]string{"Namespace": "History: the namespace of the action's configuration"},
		},
		{
			config: helmconfig.ListConfig{},
			apply: func(cfg any) (any, error) {
				a, ls := &action.List{}, cfg.(helmconfig.ListConfig)
				applyListConfig(a, &ls)
				return a, nil
			},
		},
	} {
		typ := reflect.TypeOf(tc.config)
		seen := map[string]bool{}
		for i := range typ.NumField() {
			f := typ.Field(i)
			seen[f.Name] = true
			if tc.elsewhere[f.Name] != "" {
				continue
			}
			cfg := reflect.New(typ).Elem()
			switch v := cfg.Field(i); v.Kind() {
			case reflect.Bool:
				v.SetBool(true)
			case reflect.String:
				v.SetString("x")
			case reflect.Int, reflect.Int64:
				v.SetInt(7)
			case reflect.Uint:
				v.SetUint(1)
			default:
				t.Fatalf("%s.%s (%s) has no sample value: add one so the field is checked", typ.Name(), f.Name, f.Type)
			}
			with, err := tc.apply(cfg.Interface())
			if err != nil {
				continue // refused
			}
			without, err := tc.apply(tc.config)
			if err != nil {
				t.Fatalf("%s without any setting: %v", typ.Name(), err)
			}
			if reflect.DeepEqual(with, without) {
				t.Errorf("%s.%s changes nothing and is not refused: whoever sets it is not told", typ.Name(), f.Name)
			}
		}
		for name := range tc.elsewhere {
			if !seen[name] {
				t.Errorf("%s has no field %s: remove it from the list", typ.Name(), name)
			}
		}
	}
}

// The switches of ListConfig choose the states, and an explicit mask wins over them.
func TestListStates(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  helmconfig.ListConfig
		want action.ListStates
	}{
		"nothing asked":       {helmconfig.ListConfig{}, action.ListDeployed | action.ListFailed},
		"all is not a state":  {helmconfig.ListConfig{All: true}, action.ListDeployed | action.ListFailed},
		"one switch":          {helmconfig.ListConfig{Superseded: true}, action.ListSuperseded},
		"a switch beside all": {helmconfig.ListConfig{All: true, Superseded: true}, action.ListSuperseded},
		"the mask wins":       {helmconfig.ListConfig{Superseded: true, StateMask: helmconfig.ListStates(action.ListFailed)}, action.ListFailed},
	} {
		a := action.NewList(&action.Configuration{})
		applyListConfig(a, &tc.cfg)
		if a.StateMask != tc.want || a.All != tc.cfg.All {
			t.Errorf("%s: mask %v, all %v; want %v, %v", name, a.StateMask, a.All, tc.want, tc.cfg.All)
		}
	}
}
