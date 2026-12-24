//go:build envtest

package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// plumbing#322/#332: the read of each target that decides whether the merge strips apply (Reconcile's
// step 4, the heal's and the retry's readLive) marks a target absent on ANY error. The decision is
// unchanged; a failure other than NotFound is now reported to the client's debug log, once per target.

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
