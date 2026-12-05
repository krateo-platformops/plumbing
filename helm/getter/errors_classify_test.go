package getter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

type verdict struct{ notFound, unauthorized bool }

func classify(err error) verdict {
	return verdict{errors.Is(err, ErrChartNotFound), errors.Is(err, ErrUnauthorized)}
}

func TestClassify_HTTPStatus(t *testing.T) {
	cases := []struct {
		code int
		want verdict
	}{
		{404, verdict{notFound: true}},
		{401, verdict{unauthorized: true}},
		{403, verdict{unauthorized: true}},
		{500, verdict{}},
		{503, verdict{}},
		{429, verdict{}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			srv := statusServer(tc.code)
			defer srv.Close()
			// .tgz path, and index.yaml path (repository URI).
			for name, uri := range map[string]string{"tgz": srv.URL + "/c-1.0.0.tgz", "index": srv.URL} {
				_, _, err := Get(context.Background(), uri, WithRepo("c"), WithVersion("1.0.0"))
				if got := classify(err); got != tc.want {
					t.Errorf("%s: classify = %+v, want %+v (%v)", name, got, tc.want, err)
				}
				var se *HTTPStatusError
				if !errors.As(err, &se) || se.StatusCode != tc.code {
					t.Fatalf("%s: errors.As *HTTPStatusError failed: %v", name, err)
				}
				wantText := "failed to fetch " + srv.URL + "/index.yaml : " + se.Status
				if name == "tgz" {
					wantText = "failed to fetch " + srv.URL + "/c-1.0.0.tgz : " + se.Status
				}
				if se.Error() != wantText {
					t.Errorf("%s: Error() = %q, want %q", name, se.Error(), wantText)
				}
			}
		})
	}
}

func TestClassify_IndexLacksEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("apiVersion: v1\nentries:\n  app:\n    - name: app\n      version: 1.0.0\n      urls: [app-1.0.0.tgz]\n"))
	}))
	defer srv.Close()
	for name, tc := range map[string]struct{ chart, version, text string }{
		"missing version": {"app", "9.9.9", "failed to get chart app@9.9.9 from index: no chart version found for app-9.9.9"},
		"missing chart":   {"nope", "1.0.0", "failed to get chart nope@1.0.0 from index: no chart name found"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := (&repoGetter{}).Get(context.Background(), GetOptions{URI: srv.URL, Repo: tc.chart, Version: tc.version})
			if got := classify(err); got != (verdict{notFound: true}) {
				t.Fatalf("classify = %+v (%v)", got, err)
			}
			if err.Error() != tc.text {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.text)
			}
		})
	}
	// An invalid constraint is the caller's mistake, not a missing chart.
	_, _, err := (&repoGetter{}).Get(context.Background(), GetOptions{URI: srv.URL, Repo: "app", Version: "not a version"})
	if err == nil || errors.Is(err, ErrChartNotFound) {
		t.Errorf("invalid constraint classified not found: %v", err)
	}
}

func TestClassify_NetworkError(t *testing.T) {
	srv := statusServer(200)
	uri := srv.URL
	srv.Close()
	for name, u := range map[string]string{"tgz": uri + "/c-1.0.0.tgz", "index": uri} {
		_, _, err := Get(context.Background(), u, WithRepo("c"), WithVersion("1.0.0"))
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		if got := classify(err); got != (verdict{}) {
			t.Errorf("%s: network error classified %+v: %v", name, got, err)
		}
	}
}

func respErr(status int, codes ...string) *errcode.ErrorResponse {
	u, _ := url.Parse("https://registry.example/v2/x/manifests/1.0.0")
	er := &errcode.ErrorResponse{Method: "GET", URL: u, StatusCode: status}
	for _, c := range codes {
		er.Errors = append(er.Errors, errcode.Error{Code: c, Message: "m"})
	}
	return er
}

func TestClassify_OCIWrap(t *testing.T) {
	cases := []struct {
		name string
		err  *errcode.ErrorResponse
		want verdict
	}{
		{"404", respErr(404), verdict{notFound: true}},
		{"MANIFEST_UNKNOWN", respErr(400, errcode.ErrorCodeManifestUnknown), verdict{notFound: true}},
		{"NAME_UNKNOWN", respErr(400, errcode.ErrorCodeNameUnknown), verdict{notFound: true}},
		{"BLOB_UNKNOWN", respErr(400, errcode.ErrorCodeBlobUnknown), verdict{notFound: true}},
		{"401", respErr(401), verdict{unauthorized: true}},
		{"UNAUTHORIZED", respErr(400, errcode.ErrorCodeUnauthorized), verdict{unauthorized: true}},
		{"403", respErr(403), verdict{unauthorized: true}},
		{"DENIED", respErr(400, errcode.ErrorCodeDenied), verdict{unauthorized: true}},
		{"500", respErr(500), verdict{}},
		{"503", respErr(503), verdict{}},
		{"429", respErr(429, "TOOMANYREQUESTS"), verdict{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := tc.err.Error()
			// Through the same function and the same %w wrapping the getter uses.
			err := fmt.Errorf("failed to fetch manifest: %w", classifyFetchErr(tc.err, "manifest", false))
			if got := classify(err); got != tc.want {
				t.Errorf("classify = %+v, want %+v", got, tc.want)
			}
			var er *errcode.ErrorResponse
			if !errors.As(err, &er) || er != tc.err {
				t.Errorf("errors.As *errcode.ErrorResponse failed")
			}
			if err.Error() != "failed to fetch manifest: "+orig {
				t.Errorf("Error() = %q", err.Error())
			}
			// A pinned request wraps the same way.
			if got := classify(classifyFetchErr(tc.err, "manifest", true)); got != tc.want {
				t.Errorf("pinned classify = %+v, want %+v", got, tc.want)
			}
		})
	}
	nf := fmt.Errorf("sha256:abc: %w", errdef.ErrNotFound)
	if got := classify(classifyFetchErr(nf, "manifest", false)); got != (verdict{notFound: true}) {
		t.Errorf("errdef.ErrNotFound classify = %+v", got)
	}
	if wrapRegistryErr(nil) != nil {
		t.Error("nil must stay nil")
	}
	plain := errors.New("dial tcp: connection refused")
	if wrapRegistryErr(plain) != plain {
		t.Error("an unclassifiable error must pass through untouched")
	}
}

// statusRegistry answers every request with code (and an OCI error body when body is set).
func statusRegistry(code int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.WriteHeader(200)
			return
		}
		if body != "" && r.Method != http.MethodHead {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(code)
		if r.Method != http.MethodHead {
			w.Write([]byte(body))
		}
	}))
}

func TestClassify_OCIThroughGetter(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want verdict
	}{
		{"404", 404, "", verdict{notFound: true}},
		{"404 MANIFEST_UNKNOWN", 404, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"x"}]}`, verdict{notFound: true}},
		{"401", 401, "", verdict{unauthorized: true}},
		{"403 DENIED", 403, `{"errors":[{"code":"DENIED","message":"x"}]}`, verdict{unauthorized: true}},
		// 5xx and 429 are covered by TestClassify_OCIWrap: oras-go's retry transport makes them take seconds here.
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := statusRegistry(tc.code, tc.body)
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			_, _, err := NewOCIGetter().Get(context.Background(), GetOptions{URI: "oci://" + host + "/test/chart:1.0.0"})
			if err == nil {
				t.Fatal("expected error")
			}
			if got := classify(err); got != tc.want {
				t.Errorf("classify = %+v, want %+v (%v)", got, tc.want, err)
			}
		})
	}
	// A closed registry is a connection error: neither.
	srv := statusRegistry(200, "")
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	_, _, err := NewOCIGetter().Get(context.Background(), GetOptions{URI: "oci://" + host + "/test/chart:1.0.0"})
	if err == nil || classify(err) != (verdict{}) {
		t.Errorf("connection error: %v", err)
	}
}

// A .prov failure is a provenance failure only: the chart is present, only verification failed.
func TestClassify_ProvFailureIsOnlyProvenance(t *testing.T) {
	for _, code := range []int{404, 403, 401} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".prov") {
					w.WriteHeader(code)
					return
				}
				w.Write([]byte("fake-tgz-content"))
			}))
			defer srv.Close()
			_, err := (&tgzGetter{}).getSigned(context.Background(), GetOptions{URI: srv.URL + "/c-1.0.0.tgz"})
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, ErrProvenance) {
				t.Errorf("not ErrProvenance: %v", err)
			}
			var se *HTTPStatusError
			if !errors.As(err, &se) || se.StatusCode != code {
				t.Errorf("errors.As *HTTPStatusError failed: %v", err)
			} else if want := "failed to fetch " + srv.URL + "/c-1.0.0.tgz.prov : " + se.Status; se.Error() != want {
				t.Errorf("Error() = %q, want %q", se.Error(), want)
			}
			if got := classify(err); got != (verdict{}) {
				t.Errorf("classify = %+v, want neither", got)
			}
		})
	}
	// The same chart URL failing as the chart itself still classifies.
	srv := statusServer(404)
	defer srv.Close()
	_, err := (&tgzGetter{}).getSigned(context.Background(), GetOptions{URI: srv.URL + "/c-1.0.0.tgz"})
	if !errors.Is(err, ErrChartNotFound) || errors.Is(err, ErrProvenance) {
		t.Errorf("chart 404 in getSigned: %v", err)
	}
}

func TestClassify_OCIProvLayerFailureIsOnlyProvenance(t *testing.T) {
	chart := []byte("chart-bytes")
	prov := []byte("prov-bytes")
	cd, pd := digest.FromBytes(chart), digest.FromBytes(prov)
	m := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json", Digest: digest.FromString("{}"), Size: 2},
		Layers: []ocispec.Descriptor{
			{MediaType: ChartLayerMediaType, Digest: cd, Size: int64(len(chart))},
			{MediaType: ProvLayerMediaType, Digest: pd, Size: int64(len(prov))},
		},
	}
	mj, _ := json.Marshal(m)
	for _, code := range []int{404, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v2/":
				case strings.Contains(r.URL.Path, "/manifests/"):
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", digest.FromBytes(mj).String())
					w.Header().Set("Content-Length", fmt.Sprint(len(mj)))
					if r.Method != http.MethodHead {
						w.Write(mj)
					}
				case strings.HasSuffix(r.URL.Path, cd.String()):
					w.Header().Set("Docker-Content-Digest", cd.String())
					w.Write(chart)
				default:
					w.WriteHeader(code)
				}
			}))
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			_, err := NewOCIGetter().(*ociGetter).getSigned(context.Background(), GetOptions{URI: "oci://" + host + "/test/chart:1.0.0"})
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, ErrProvenance) {
				t.Errorf("not ErrProvenance: %v", err)
			}
			if got := classify(err); got != (verdict{}) {
				t.Errorf("classify = %+v, want neither: %v", got, err)
			}
		})
	}
}
