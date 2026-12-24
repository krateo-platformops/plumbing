package getter

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// An OCI layer whose manifest states more than MaxResponseSize is ErrResponseTooLarge on every path
// that reads it, and none of it is requested.
func TestOCILayerAboveTheLimit(t *testing.T) {
	const tooLarge = MaxResponseSize + 1
	archive := "sha256:" + strings.Repeat("a", 64)

	for _, tc := range []struct {
		name        string
		chart, prov int64
		opts        func(manifestDigest string) []Option
	}{
		{"tag alone", tooLarge, 10, func(string) []Option { return []Option{WithVersion("0.1.0")} }},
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

// The stream of a chart asked for by tag ends with an error above the limit, never with io.EOF.
func TestLimitedReadCloser(t *testing.T) {
	const limit = 1000
	for _, size := range []int{0, 1, limit - 1, limit, limit + 1, 3 * limit} {
		for name, wrap := range map[string]func(io.Reader) io.Reader{
			"whole": func(r io.Reader) io.Reader { return r }, "byte by byte": iotest.OneByteReader, "data with EOF": iotest.DataErrReader,
		} {
			data := bytes.Repeat([]byte("c"), size)
			l := &limitedReadCloser{ReadCloser: io.NopCloser(wrap(bytes.NewReader(data))), left: limit, limit: limit}
			got, err := io.ReadAll(l)
			if len(got) != min(size, limit) {
				t.Errorf("%s, %d bytes: got %d", name, size, len(got))
			}
			if tooLarge := size > limit; tooLarge != errors.Is(err, ErrResponseTooLarge) || (!tooLarge && err != nil) {
				t.Errorf("%s, %d bytes: error = %v", name, size, err)
			}
			if size > limit {
				if n, err := l.Read(make([]byte, 10)); n != 0 || !errors.Is(err, ErrResponseTooLarge) {
					t.Errorf("%s, %d bytes: reading on gives %d bytes and %v", name, size, n, err)
				}
			}
		}
	}
}

// A chart asked for by tag comes through the limited stream, so the check above holds for it.
func TestOCIStreamIsLimited(t *testing.T) {
	reg, host := startTagRegistry(t)
	reg.push("0.1.0", "content")
	r, _, err := Get(t.Context(), "oci://"+host+"/charts/mychart", WithVersion("0.1.0"))
	if err != nil {
		t.Fatal(err)
	}
	l, ok := r.(*limitedReadCloser)
	if !ok {
		t.Fatalf("got a %T, want a *limitedReadCloser", r)
	}
	defer l.Close()
	if got := chartText(t, l); got != "content" {
		t.Fatalf("chart = %q", got)
	}
}
