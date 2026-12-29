//go:build envtest

package request

import (
	"context"
	"encoding/base64"
	"net/http"
	"reflect"
	"testing"

	"github.com/krateo-platformops/plumbing/endpoints"
	"github.com/krateo-platformops/plumbing/http/response"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	"github.com/krateo-platformops/plumbing/ptr"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// What a real apiserver answers for a missing object, and for a kind and an address it doesn't have.
func TestEnvtest_ErrorDetails(t *testing.T) {
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = env.Stop() }()
	server, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ep := &endpoints.Endpoint{
		ServerURL:                server.String(),
		CertificateAuthorityData: base64.StdEncoding.EncodeToString(cfg.CAData),
		ClientCertificateData:    base64.StdEncoding.EncodeToString(cfg.CertData),
		ClientKeyData:            base64.StdEncoding.EncodeToString(cfg.KeyData),
	}

	for _, c := range []struct {
		name, verb, path string
		want             *response.StatusDetails
	}{
		{"a missing object", http.MethodGet, "/api/v1/namespaces/default/configmaps/nope", &response.StatusDetails{Name: "nope", Kind: "configmaps"}},
		{"deleting a missing object of a group", http.MethodDelete, "/apis/rbac.authorization.k8s.io/v1/namespaces/default/roles/nope",
			&response.StatusDetails{Name: "nope", Group: "rbac.authorization.k8s.io", Kind: "roles"}},
		{"a kind that isn't there", http.MethodGet, "/api/v1/namespaces/default/things/nope", nil},
		{"a group that isn't there", http.MethodGet, "/apis/g.example.org/v1/namespaces/default/things/nope", nil},
	} {
		do := func(details bool) *response.Status {
			return Do(context.Background(), RequestOptions{RequestInfo: RequestInfo{Path: c.path, Verb: ptr.To(c.verb)}, Endpoint: ep, ErrorDetails: details})
		}
		st := do(true)
		if st.Code != http.StatusNotFound || !reflect.DeepEqual(st.Details, c.want) {
			t.Errorf("%s: code %d, details %+v, want 404 and %+v (%s)", c.name, st.Code, st.Details, c.want, st.Message)
		}
		if st := do(false); st.Code != http.StatusNotFound || st.Details != nil {
			t.Errorf("%s, without the option: code %d, details %+v", c.name, st.Code, st.Details)
		}
	}
}
