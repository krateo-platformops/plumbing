//go:build envtest

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// plumbing#322/#332: the read of each target that decides whether the merge strips apply (Reconcile's
// step 4, the heal's and the retry's readLive) marks a target absent on ANY error, and a failure other than
// NotFound is reported to the client's debug log, once per target. Reconcile and the heal then leave such a
// target alone and return the error; the upgrade and the retry read it again before they write.

// denyGets answers the first n GETs of .../configmaps/<name> for each name in deny with the status
// code, in place of the apiserver; later reads (helm's own) reach it. So what differs between two
// codes is only how the lookup under test read the failure.
type denyGets struct {
	mu   sync.Mutex
	deny map[string]*deny
}

type deny struct{ code, skip, n int }

func (d *denyGets) set(name string, code, skip, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deny = map[string]*deny{name: {code, skip, n}}
}

func (d *denyGets) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deny = nil
}

func (d *denyGets) wrap(cfg *rest.Config) *rest.Config {
	rc := rest.CopyConfig(cfg)
	rc.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/configmaps/") {
				d.mu.Lock()
				code := 0
				if x := d.deny[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]; x != nil {
					if x.skip > 0 {
						x.skip--
					} else if x.n > 0 {
						x.n--
						code = x.code
					}
				}
				d.mu.Unlock()
				if code != 0 {
					reason := metav1.StatusReasonForbidden
					if code == http.StatusNotFound {
						reason = metav1.StatusReasonNotFound
					}
					body, _ := json.Marshal(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
						Status: metav1.StatusFailure, Code: int32(code), Reason: reason, Message: "injected " + string(reason)})
					return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}},
						Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
				}
			}
			return next.RoundTrip(r)
		})
	})
	return rc
}

// reports are the lookup reports about the ConfigMap name.
func (l *logs) reports(name string) []string {
	var out []string
	for _, m := range l.all() {
		if strings.Contains(m, "/default/"+name+" failed") {
			out = append(out, m)
		}
	}
	return out
}

func TestEnvtest_LookupFailuresAreReportedOnEveryReadThatProducesAbsent(t *testing.T) {
	e := &healEnv{retryEnv: newRetryEnv(t)}
	e.url = serveFiles(t, healChart())
	var gate denyGets
	var l logs
	cc, err := NewCachedClients(gate.wrap(e.hc.restConfig))
	if err != nil {
		t.Fatal(err)
	}
	hc2, err := NewClient(gate.wrap(e.hc.restConfig), asCDC(), WithNamespace("default"), testCache(t), WithCachedClients(&cc), func(c *client) error { c.debugLog = l.logf; return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc2.Close() })
	ctx := context.Background()

	// Only a failure is reported, not a target that is not there.
	cases := []struct {
		name     string
		code     int
		wantReps int
	}{{"forbidden", http.StatusForbidden, 1}, {"notfound", http.StatusNotFound, 0}}

	t.Run("Reconcile step 4", func(t *testing.T) {
		outcomes := map[string]string{}
		for _, c := range cases {
			rel := "obsrec" + c.name
			e.install(t, rel, map[string]any{})
			l.reset()
			gate.set(rel+"-a", c.code, 0, 1)
			res, rerr := hc2.Reconcile(ctx, rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3, ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{}}})
			gate.clear()
			if got := l.reports(rel + "-a"); len(got) != c.wantReps || (c.wantReps == 1 && !strings.Contains(got[0], "Forbidden")) {
				t.Errorf("%s: reports = %q, want %d", c.name, got, c.wantReps)
			}
			outcomes[c.name] = outcomeOf(res, rerr, rel)
		}
		if o := outcomes["forbidden"]; !strings.Contains(o, "reading v1/ConfigMap/default/REL-a") || !strings.HasSuffix(o, "changed:false") {
			t.Errorf("a target that cannot be read: %q, want the error and no change", o)
		}
		if o := outcomes["notfound"]; o != "err:<nil> changed:false" {
			t.Errorf("a target that is not there: %q", o)
		}
	})

	t.Run("failed-release heal", func(t *testing.T) {
		outcomes := map[string]string{}
		for _, c := range cases {
			rel := "obsheal" + c.name
			e.install(t, rel, map[string]any{})
			if err := e.upgrade(rel, map[string]any{"k": "v2", "pre": "bad"}); err == nil {
				t.Fatal("control: the pre-upgrade hook must fail")
			}
			l.reset()
			gate.set(rel+"-a", c.code, 0, 2)
			res, rerr := hc2.Reconcile(ctx, rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3,
				ActionConfig:   &helmconfig.ActionConfig{Values: map[string]any{"k": "v2", "pre": "bad"}},
				BeforeRevision: func(context.Context) error { return errNotRecorded }})
			gate.clear()
			if res == nil || res.FailedReleaseHeal == nil {
				t.Fatalf("%s: no heal: err=%v", c.name, rerr)
			}
			// Reconcile's step 4 and the heal each read the target: one report from each.
			if got := l.reports(rel + "-a"); len(got) != 2*c.wantReps {
				t.Errorf("%s: reports = %q, want %d (step 4 and the heal)", c.name, got, 2*c.wantReps)
			}
			h := res.FailedReleaseHeal
			outcomes[c.name] = fmt.Sprintf("%s heal err=%v created=%d patched=%d", outcomeOf(res, rerr, rel), h.Err, h.Created, h.PatchedUpdated)
		}
		if o := outcomes["forbidden"]; !strings.Contains(o, "heal err=healing against revision 2") || !strings.HasSuffix(o, "created=0 patched=0") {
			t.Errorf("a target that cannot be read: %q, want the heal's error and nothing written", o)
		}
		if o := outcomes["notfound"]; !strings.Contains(o, "heal err=<nil>") {
			t.Errorf("a target that is not there: %q", o)
		}
	})

	// Upgrade of a failed, recorded release merges from the record; the read of the render's targets
	// that adopts the live ones (fromBaseline) is the first GET of each.
	t.Run("upgrade from a failed revision (baseline)", func(t *testing.T) {
		outcomes := map[string]string{}
		for _, c := range cases {
			rel := "obsupg" + c.name
			e.install(t, rel, map[string]any{})
			if err := e.upgrade(rel, map[string]any{"k": "v2", "pre": "bad"}); err == nil {
				t.Fatal("control: the pre-upgrade hook must fail")
			}
			l.reset()
			gate.set(rel+"-a", c.code, 0, 1)
			_, rerr := hc2.Upgrade(ctx, rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3,
				ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "v2"}}})
			gate.clear()
			if got := l.reports(rel + "-a"); len(got) != c.wantReps {
				t.Errorf("%s: reports = %q, want %d (err=%v)", c.name, got, c.wantReps, rerr)
			}
			outcomes[c.name] = strings.ReplaceAll("err:"+errString(rerr)+" a="+e.data(t, rel+"-a"), rel, "REL")
		}
		if outcomes["forbidden"] != outcomes["notfound"] {
			t.Errorf("the decision changed with the error: forbidden %q, notfound %q", outcomes["forbidden"], outcomes["notfound"])
		}
		t.Logf("upgrade outcome: %s", outcomes["forbidden"])
	})

	t.Run("failed-install retry", func(t *testing.T) {
		url := serveFiles(t, leftoverChart())
		outcomes := map[string]string{}
		for _, c := range cases {
			rel := "obsretry" + c.name
			e.first(t, rel, url, map[string]any{"post": "bad"})
			l.reset()
			gate.set(rel+"-ok", c.code, 1, 1) // helm's own conflict check reads first
			op, rerr := hc2.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default", RetryFailed: true, MaxHistory: 3,
				ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"edited": true, "k": "v2"}}})
			gate.clear()
			if got := l.reports(rel + "-ok"); len(got) != c.wantReps {
				t.Errorf("%s: reports = %q, want %d (err=%v, log=%q)", c.name, got, c.wantReps, rerr, l.all())
			}
			s := "err:" + errString(rerr)
			if op != nil && op.Release != nil {
				s += " " + string(op.Release.Status)
			}
			outcomes[c.name] = strings.ReplaceAll(s, rel, "REL")
		}
		if outcomes["forbidden"] != outcomes["notfound"] {
			t.Errorf("the decision changed with the error: forbidden %q, notfound %q", outcomes["forbidden"], outcomes["notfound"])
		}
	})
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// outcomeOf is what a Reconcile did, with the object names left out.
func outcomeOf(res *helmconfig.ReconcileResult, err error, rel string) string {
	s := "err:" + errString(err)
	if res != nil {
		s += fmt.Sprintf(" changed:%v", res.Changed)
	}
	return strings.ReplaceAll(s, rel, "REL")
}
