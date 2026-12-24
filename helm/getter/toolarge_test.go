package getter

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// An OCI layer whose manifest states more than MaxResponseSize is ErrResponseTooLarge on every path
// that reads it whole, and none of it is requested.
func TestOCILayerAboveTheLimit(t *testing.T) {
	const tooLarge = MaxResponseSize + 1
	archive := "sha256:" + strings.Repeat("a", 64)

	for _, tc := range []struct {
		name        string
		chart, prov int64
		opts        func(manifestDigest string) []Option
	}{
		{"pinned manifest digest", tooLarge, 10, func(d string) []Option { return []Option{WithDigest(d)} }},
		{"archive digest", tooLarge, 10, func(string) []Option { return []Option{WithVersion("0.1.0"), WithArchiveDigest(archive)} }},
		{"provenance, the chart", tooLarge, 10, func(string) []Option {
			return []Option{WithVersion("0.1.0"), WithVerify(newSigner(t, "owner").keyring)}
		}},
		{"provenance, the signature", 10, tooLarge, func(string) []Option {
			return []Option{WithVersion("0.1.0"), WithVerify(newSigner(t, "owner").keyring)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mj, err := json.Marshal(ocispec.Manifest{
				Versioned: specs.Versioned{SchemaVersion: 2},
				MediaType: ocispec.MediaTypeImageManifest,
				Config:    ocispec.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json", Digest: digest.FromString("{}"), Size: 2},
				Layers: []ocispec.Descriptor{
					{MediaType: ChartLayerMediaType, Digest: digest.FromString("chart"), Size: tc.chart},
					{MediaType: ProvLayerMediaType, Digest: digest.FromString("prov"), Size: tc.prov},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			md := digest.FromBytes(mj).String()
			var blobs atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "/manifests/") {
					blobs.Add(1)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
				w.Header().Set("Docker-Content-Digest", md)
				_, _ = w.Write(mj)
			}))
			t.Cleanup(srv.Close)

			_, err = getBytes(t, "oci://"+strings.TrimPrefix(srv.URL, "http://")+"/charts/mychart", tc.opts(md)...)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("error = %v, want ErrResponseTooLarge", err)
			}
			if n := blobs.Load(); n != 0 {
				t.Fatalf("%d layer requests, want none", n)
			}
		})
	}
}
