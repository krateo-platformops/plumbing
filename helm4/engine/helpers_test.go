package engine

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/helm4"
	release "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/client-go/rest"
)

// asCDC is how the composition controller builds its client: one field manager of its own, the chart wins
// over other managers.
func asCDC() ClientOption {
	return func(c *client) error {
		c.defaultTimeout = 2 * time.Minute
		return WithApply(helm4.WithFieldManager("krateo-composition-dynamic-controller"), helm4.WithForceConflicts(true))(c)
	}
}

// confClient is a client good enough to configure actions with, without a cluster.
func confClient(t *testing.T) *client { return &client{h4: testH4(t)} }

func testH4(t testing.TB) *helm4.Client {
	t.Helper()
	h, err := helm4.NewClient(&rest.Config{Host: "http://127.0.0.1:1"}, helm4.WithFieldManager("krateo-composition-dynamic-controller"), helm4.WithForceConflicts(true))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// mustV1 is a stored release in this package's shape.
func mustV1(t *testing.T, r any, err error) *release.Release {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	v, err := v1Release(r)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// withDebugLog sends this package's debug lines to a test's own function.
func withDebugLog(f func(format string, v ...any)) ClientOption {
	return func(c *client) error {
		c.debugLog = f
		return nil
	}
}

// stores reports whether r is a write the server keeps. The engine asks about a render's fields with dry runs.
func stores(r *http.Request) bool {
	return r.Method != http.MethodGet && r.URL.Query().Get("dryRun") == ""
}

// creates reports the request that writes the object resource/name: Helm 4 creates with a server-side apply,
// a PATCH that names the object.
func creates(r *http.Request, resource, name string) bool {
	return stores(r) && r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+resource+"/"+name)
}
