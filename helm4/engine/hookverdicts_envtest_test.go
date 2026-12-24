//go:build envtest

package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func hookedBinding(name, events, policy string) string {
	d := fmt.Sprintf(`apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .Release.Name }}-%s
  namespace: default
  annotations:
    helm.sh/hook: %s
`, name, events)
	if policy != "" {
		d += "    helm.sh/hook-delete-policy: " + policy + "\n"
	}
	return d + `roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view}
subjects:
- {kind: ServiceAccount, name: {{ .Values.who | default "a" }}, namespace: default}
`
}

// Every hook object an operation wrote is named, with the uid it had: created once per run, deleted when its
// deletion is asked for and it was there, and never a deletion of something that was not.
func TestEnvtest_HooksAreNamedInTheResult(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	const rel = "hk"
	url := serveFiles(t, map[string]string{
		"Chart.yaml":         chartYAML,
		"templates/cm.yaml":  cmDoc("cm", "  a: \"1\"\n"),
		"templates/std.yaml": hookedBinding("std", "pre-install,pre-upgrade", ""),
		"templates/tmp.yaml": hookedBinding("tmp", "post-install,post-upgrade", "before-hook-creation,hook-succeeded"),
		"templates/two.yaml": hookedBinding("two", "pre-upgrade,post-upgrade", ""),
		"templates/del.yaml": hookedBinding("del", "pre-delete", ""),
	})
	uid := func(name string) string {
		t.Helper()
		b, err := e.cs.RbacV1().RoleBindings("default").Get(ctx, rel+"-"+name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return string(b.UID)
	}
	check := func(when string, hooks []helmconfig.ObjectVerdict, want ...string) map[string][]string {
		t.Helper()
		var got []string
		uids := map[string][]string{}
		for _, v := range hooks {
			got = append(got, v.Name+" "+string(v.Change))
			uids[v.Name] = append(uids[v.Name], v.UID)
			if v.UID == "" || v.Kind != "RoleBinding" || v.Resource != "rolebindings" || v.Namespace != "default" {
				t.Errorf("%s: incomplete: %+v", when, v)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: hooks = %q, want %q", when, got, want)
		}
		return uids
	}

	op, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"})
	if err != nil {
		t.Fatal(err)
	}
	uids := check("install", op.Hooks, "hk-std created", "hk-tmp created", "hk-tmp deleted")
	if u := uids["hk-tmp"]; len(u) == 2 && u[0] != u[1] {
		t.Errorf("the binding deleted again is another one: %v", u)
	}
	if u := uids["hk-std"]; len(u) == 1 && u[0] != uid("std") {
		t.Errorf("std: uid %v, live %s", u, uid("std"))
	}
	for _, v := range op.Objects {
		if v.Kind == "RoleBinding" {
			t.Errorf("a hook is among the children: %+v", v)
		}
	}
	if op.HooksExcluded != 0 {
		t.Errorf("HooksExcluded = %d although the hooks are named", op.HooksExcluded)
	}

	// A pass that upgrades hands them on. What the install left of std is there with its old uid.
	stdUID := uid("std")
	res, err := e.hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"who": "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	uids = check("upgrade", res.Hooks, "hk-std deleted", "hk-std created", "hk-two created", "hk-tmp created", "hk-two deleted", "hk-two created", "hk-tmp deleted")
	if u := uids["hk-two"]; len(u) == 3 && (u[0] != u[1] || u[2] == u[0]) {
		t.Errorf("two: created, deleted and created again with uids %v", u)
	}

	if u := uids["hk-std"]; len(u) == 2 && (u[0] != stdUID || u[1] != uid("std") || u[1] == stdUID) {
		t.Errorf("std: deleted %s, created %s; it was %s and is %s", u[0], u[1], stdUID, uid("std"))
	}

	// An unchanged pass runs no hook.
	res, err = e.hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"who": "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	check("unchanged", res.Hooks)

	op, err = e.hc.Uninstall(ctx, rel, &helmconfig.UninstallConfig{})
	if err != nil {
		t.Fatal(err)
	}
	check("uninstall", op.Hooks, "hk-del created")
}

// A deletion the apiserver refuses: the operation fails, its result names the object as not deleted with the uid
// it still has, the release isn't taken for finished, and the next pass asks again. A child and a hook alike.
func TestEnvtest_ARefusedDeletionIsNamedAndTriedAgain(t *testing.T) {
	for _, c := range []struct{ name, object string }{{"child", "gone"}, {"hook", "hk"}} {
		t.Run(c.name, func(t *testing.T) {
			e := newWNEnv(t)
			ctx := context.Background()
			rel := "rd" + c.name
			url := serveFiles(t, map[string]string{
				"Chart.yaml":          chartYAML,
				"templates/cm.yaml":   cmDoc("cm", "  k: {{ .Values.k | default \"v1\" | quote }}\n"),
				"templates/gone.yaml": unlessEdited + cmDoc("gone", "  a: b\n") + "{{- end }}\n",
				"templates/hk.yaml":   hookDoc("hk", "post-install,post-upgrade", "never"),
			})
			if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			object := rel + "-" + c.object
			live, err := e.cs.CoreV1().ConfigMaps("default").Get(ctx, object, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			refused, refuse := 0, true
			rc := rest.CopyConfig(e.hc.restConfig)
			rc.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return roundTrip(func(r *http.Request) (*http.Response, error) {
					if refuse && r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/"+object) {
						refused++
						return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
							Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))}, nil
					}
					return next.RoundTrip(r)
				})
			})
			hc, err := NewClient(rc, asCDC(), WithNamespace("default"), testCache(t), WithCachedClients(e.hc.cachedClients))
			if err != nil {
				t.Fatal(err)
			}
			pass := func() (*helmconfig.ReconcileResult, error) {
				return hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"edited": true, "k": "v2"}}})
			}
			for i := 1; i <= 2; i++ {
				res, err := pass()
				if err == nil {
					t.Fatalf("pass %d: no error although the deletion was refused", i)
				}
				if refused < i {
					t.Errorf("pass %d did not ask again (%d requests so far)", i, refused)
				}
				if res == nil {
					t.Fatalf("pass %d: no result beside the error: %v", i, err)
				}
				list := res.Objects
				if c.name == "hook" {
					list = res.Hooks
				}
				found := false
				for _, v := range list {
					if v.Name != object {
						continue
					}
					found = true
					if v.Change != helmconfig.ChangeDeleteNotDone || v.Verb != "delete" || v.UID != string(live.UID) {
						t.Errorf("pass %d: %+v, want deleteNotDone with uid %s", i, v, live.UID)
					}
				}
				if !found {
					t.Errorf("pass %d: %s is not in the result: %+v", i, object, list)
				}
				r, err := e.hc.GetRelease(ctx, rel, &helmconfig.GetConfig{})
				if err != nil || r.Status == helmconfig.StatusDeployed && r.Revision > 1 {
					t.Errorf("pass %d: the release is revision %d %s (%v)", i, r.Revision, r.Status, err)
				}
			}
			refuse = false
			if _, err := pass(); err != nil {
				t.Fatalf("once allowed: %v", err)
			}
			now, err := e.cs.CoreV1().ConfigMaps("default").Get(ctx, object, metav1.GetOptions{})
			if err == nil && now.UID == live.UID {
				t.Error("the object is still the old one")
			}
			if (err == nil) != (c.name == "hook") { // the hook is created again, the child is gone
				t.Errorf("after the last pass: %v", err)
			}
			if r, err := e.hc.GetRelease(ctx, rel, &helmconfig.GetConfig{}); err != nil || r.Status != helmconfig.StatusDeployed {
				t.Errorf("the release is %v (%v)", r, err)
			}
		})
	}
}
