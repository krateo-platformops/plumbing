package getter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/krateo-platformops/plumbing/helm/getter/cache"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// tagRegistry is an in-process OCI registry that keeps several manifests and MOVES tags, which
// mockOCIRegistry (one fixed manifest for every reference) cannot do.
type tagRegistry struct {
	mu        sync.Mutex
	manifests map[string][]byte // manifest digest -> bytes
	blobs     map[string][]byte // blob digest -> bytes
	tags      map[string]string // tag -> manifest digest
	requested []string          // every manifest reference requested, in order

	// tamperManifest, when it returns non-nil for a digest, is served instead of the stored bytes
	// under the digest's own Docker-Content-Digest header (a registry lying about content).
	tamperManifest func(d string) []byte
	// tamperBlob is the same for blobs.
	tamperBlob func(d string) []byte
	// manifestHeader overrides the Docker-Content-Digest header sent for a manifest, when set.
	manifestHeader func(d string) string
}

func newTagRegistry() *tagRegistry {
	return &tagRegistry{manifests: map[string][]byte{}, blobs: map[string][]byte{}, tags: map[string]string{}}
}

func gz(content string) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write([]byte(content))
	w.Close()
	return buf.Bytes()
}

// push stores a chart whose layer is gzip(content) and points tag at its manifest.
func (r *tagRegistry) push(tag, content string) (manifestDigest, layerDigest string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	layer := gz(content)
	ld := digest.FromBytes(layer)
	r.blobs[ld.String()] = layer
	m := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json", Digest: digest.FromString("{}"), Size: 2},
		Layers:    []ocispec.Descriptor{{MediaType: ChartLayerMediaType, Digest: ld, Size: int64(len(layer))}},
	}
	mb, _ := json.Marshal(m)
	md := digest.FromBytes(mb).String()
	r.manifests[md] = mb
	r.tags[tag] = md
	return md, ld.String()
}

func (r *tagRegistry) refs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requested...)
}

func (r *tagRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := req.URL.Path
	switch {
	case p == "/v2/" || p == "/v2":
		w.WriteHeader(http.StatusOK)
	case strings.Contains(p, "/manifests/"):
		ref := p[strings.Index(p, "/manifests/")+len("/manifests/"):]
		if req.Method == http.MethodGet {
			r.requested = append(r.requested, ref)
		}
		d := ref
		if !strings.HasPrefix(ref, "sha256:") {
			var ok bool
			if d, ok = r.tags[ref]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		body, ok := r.manifests[d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.tamperManifest != nil {
			if t := r.tamperManifest(d); t != nil {
				body = t
			}
		}
		hd := d
		if r.manifestHeader != nil {
			hd = r.manifestHeader(d)
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", hd)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		if req.Method != http.MethodHead {
			w.Write(body)
		}
	case strings.Contains(p, "/blobs/"):
		d := p[strings.Index(p, "/blobs/")+len("/blobs/"):]
		body, ok := r.blobs[d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.tamperBlob != nil {
			if t := r.tamperBlob(d); t != nil {
				body = t
			}
		}
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func startTagRegistry(t *testing.T) (*tagRegistry, string) {
	t.Helper()
	r := newTagRegistry()
	s := httptest.NewServer(r)
	t.Cleanup(s.Close)
	return r, strings.TrimPrefix(s.URL, "http://")
}

func chartText(t *testing.T, rd io.Reader) string {
	t.Helper()
	gr, err := gzip.NewReader(rd)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	b, _ := io.ReadAll(gr)
	return string(b)
}

func TestDigest_FetchesThePinnedChartNeverTheTag(t *testing.T) {
	reg, host := startTagRegistry(t)
	dA, _ := reg.push("1.0.0", "CHART-A")
	dB, _ := reg.push("1.0.0", "CHART-B") // the tag now moves to B
	uri := "oci://" + host + "/test/chart"

	// Digest=A, with a Version that names the tag B is under: the tag is never consulted.
	res, err := GetResolved(context.Background(), uri, WithVersion("1.0.0"), WithDigest(dA))
	if err != nil {
		t.Fatalf("digest fetch: %v", err)
	}
	if got := chartText(t, res.Reader); got != "CHART-A" {
		t.Fatalf("digest=A returned %q", got)
	}
	if res.ManifestDigest != dA {
		t.Fatalf("ManifestDigest = %q, want %q", res.ManifestDigest, dA)
	}
	if want := "oci://" + host + "/test/chart@" + dA; res.ResolvedURI != want {
		t.Fatalf("ResolvedURI = %q, want %q", res.ResolvedURI, want)
	}
	for _, ref := range reg.refs() {
		if !strings.HasPrefix(ref, "sha256:") {
			t.Fatalf("a digest request fetched a manifest by %q", ref)
		}
	}

	// A URI that carries a tag does not make the request a tag request either.
	res, err = GetResolved(context.Background(), uri+":1.0.0", WithDigest(dA))
	if err != nil || chartText(t, res.Reader) != "CHART-A" {
		t.Fatalf("uri:tag + digest=A: %v", err)
	}

	// The tag, without a digest, is B and reports the digest it resolved to.
	res, err = GetResolved(context.Background(), uri, WithVersion("1.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	if got := chartText(t, res.Reader); got != "CHART-B" {
		t.Fatalf("tag fetch returned %q", got)
	}
	if res.ManifestDigest != dB {
		t.Fatalf("tag ManifestDigest = %q, want %q", res.ManifestDigest, dB)
	}

	// The same uri pinned in the URI itself (the existing spelling) and by Digest agree.
	res, err = GetResolved(context.Background(), uri+"@"+dA, WithDigest(dA))
	if err != nil || chartText(t, res.Reader) != "CHART-A" {
		t.Fatalf("uri@A + digest=A: %v", err)
	}

	// Get keeps its signature and honours WithDigest.
	r, _, err := Get(context.Background(), uri, WithDigest(dA))
	if err != nil || chartText(t, r) != "CHART-A" {
		t.Fatalf("Get + WithDigest: %v", err)
	}
}

func TestDigest_TamperedRegistryIsErrDigestMismatch(t *testing.T) {
	cases := []struct {
		name  string
		setup func(r *tagRegistry, mD, lD string)
	}{
		{"manifest bytes differ under the right header", func(r *tagRegistry, mD, _ string) {
			r.tamperManifest = func(d string) []byte {
				b := bytes.Clone(r.manifests[d])
				b[len(b)-2] ^= 1 // same length, other bytes
				return b
			}
		}},
		{"manifest header names another digest", func(r *tagRegistry, mD, _ string) {
			r.manifestHeader = func(string) string { return digest.FromString("other").String() }
		}},
		{"chart layer bytes differ", func(r *tagRegistry, _, lD string) {
			r.tamperBlob = func(d string) []byte {
				b := bytes.Clone(r.blobs[d])
				b[len(b)-1] ^= 1
				return b
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, host := startTagRegistry(t)
			mD, lD := reg.push("1.0.0", "CHART-A")
			tc.setup(reg, mD, lD)
			_, err := GetResolved(context.Background(), "oci://"+host+"/test/chart", WithDigest(mD))
			if !errors.Is(err, ErrDigestMismatch) {
				t.Fatalf("err = %v, want ErrDigestMismatch", err)
			}
		})
	}
}

func TestVerifyBytesDigest(t *testing.T) {
	b := []byte("x")
	good := digest.FromBytes(b).String()
	if err := verifyBytesDigest(b, good, "t"); err != nil {
		t.Fatalf("matching bytes refused: %v", err)
	}
	if err := verifyBytesDigest([]byte("y"), good, "t"); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("other bytes: err = %v, want ErrDigestMismatch", err)
	}
}

func TestDigest_MalformedIsRejectedEarly(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer s.Close()
	host := strings.TrimPrefix(s.URL, "http://")
	for _, d := range []string{
		"sha256:abc",
		"sha256:" + strings.Repeat("A", 64), // uppercase
		"sha512:" + strings.Repeat("a", 64),
		strings.Repeat("a", 64), // no algorithm
		"sha256:" + strings.Repeat("g", 64),
		"sha256:" + strings.Repeat("a", 65),
		" sha256:" + strings.Repeat("a", 64),
	} {
		_, err := GetResolved(context.Background(), "oci://"+host+"/test/chart", WithDigest(d))
		if !errors.Is(err, ErrInvalidDigest) {
			t.Errorf("digest %q: err = %v, want ErrInvalidDigest", d, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a malformed digest reached the network (%d requests)", n)
	}
}

func TestDigest_ConflictWithTheURIIsRejected(t *testing.T) {
	reg, host := startTagRegistry(t)
	dA, _ := reg.push("1.0.0", "CHART-A")
	dB, _ := reg.push("2.0.0", "CHART-B")
	_, err := GetResolved(context.Background(), "oci://"+host+"/test/chart@"+dB, WithDigest(dA))
	if !errors.Is(err, ErrDigestConflict) {
		t.Fatalf("err = %v, want ErrDigestConflict", err)
	}
	if n := len(reg.refs()); n != 0 {
		t.Fatalf("a conflicting digest reached the registry (%d manifest requests)", n)
	}
	// The same digest in both places is not a conflict.
	if _, err := GetResolved(context.Background(), "oci://"+host+"/test/chart@"+dA, WithDigest(dA)); err != nil {
		t.Fatalf("same digest twice: %v", err)
	}
}

func TestDigest_CacheKeysAreSeparate(t *testing.T) {
	uri := "oci://registry.example.com/test/chart:1.0.0"
	a := "sha256:" + strings.Repeat("a", 64)
	b := "sha256:" + strings.Repeat("b", 64)
	if cacheKeyDigest(uri, "", "") != cacheKey(uri, "") {
		t.Fatal("no digest must keep today's key byte for byte")
	}
	if cacheKeyDigest(uri, "", a) == cacheKey(uri, "") {
		t.Fatal("a digest request shares the tag request's key")
	}
	if cacheKeyDigest(uri, "", a) == cacheKeyDigest(uri, "", b) {
		t.Fatal("two digests share a key")
	}

	// End to end, both orders, with the tag spelled in the URI (same cache version as the digest request).
	for _, order := range []string{"tag first", "digest first"} {
		t.Run(order, func(t *testing.T) {
			reg, host := startTagRegistry(t)
			dA, _ := reg.push("1.0.0", "CHART-A")
			reg.push("1.0.0", "CHART-B")
			c, err := cache.NewDiskCache(cache.WithDir(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Stop()
			uri := "oci://" + host + "/test/chart:1.0.0"
			tag := func() {
				res, err := GetResolved(context.Background(), uri, WithCache(c))
				if err != nil || chartText(t, res.Reader) != "CHART-B" {
					t.Fatalf("tag request: %v", err)
				}
			}
			pinned := func() {
				res, err := GetResolved(context.Background(), uri, WithCache(c), WithDigest(dA))
				if err != nil {
					t.Fatalf("digest request: %v", err)
				}
				if got := chartText(t, res.Reader); got != "CHART-A" {
					t.Fatalf("digest request answered with %q (a tag-cached entry served a digest request)", got)
				}
				if res.ManifestDigest != dA {
					t.Fatalf("ManifestDigest = %q", res.ManifestDigest)
				}
			}
			if order == "tag first" {
				tag()
				pinned()
			} else {
				pinned()
				tag()
			}
			// Both are now cached; each is still answered by its own entry, and the tag hit
			// reports the digest stored with it.
			before := len(reg.refs())
			pinned()
			res, err := GetResolved(context.Background(), uri, WithCache(c))
			if err != nil || chartText(t, res.Reader) != "CHART-B" {
				t.Fatalf("cached tag request: %v", err)
			}
			if res.ManifestDigest == "" || res.ManifestDigest == dA {
				t.Fatalf("cached tag hit ManifestDigest = %q", res.ManifestDigest)
			}
			if after := len(reg.refs()); after != before {
				t.Fatalf("cache hits still reached the registry (%d -> %d manifest GETs)", before, after)
			}
		})
	}
}

func TestDigest_NonOCIIsRefused(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer s.Close()
	d := "sha256:" + strings.Repeat("a", 64)
	for _, uri := range []string{s.URL + "/chart-1.0.0.tgz", s.URL + "/repo"} {
		_, err := GetResolved(context.Background(), uri, WithDigest(d), WithRepo("chart"), WithVersion("1.0.0"))
		if !errors.Is(err, ErrDigestUnsupported) {
			t.Errorf("%s: err = %v, want ErrDigestUnsupported", uri, err)
		}
	}
	// The getters themselves refuse too, not only the dispatcher.
	opts := GetOptions{URI: s.URL + "/chart-1.0.0.tgz", Digest: d}
	if _, _, err := (&tgzGetter{}).Get(context.Background(), opts); !errors.Is(err, ErrDigestUnsupported) {
		t.Errorf("tgzGetter: %v", err)
	}
	opts.URI = s.URL + "/repo"
	if _, _, err := (&repoGetter{}).Get(context.Background(), opts); !errors.Is(err, ErrDigestUnsupported) {
		t.Errorf("repoGetter: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("a refused digest reached the server (%d requests)", n)
	}
}

func TestDigest_UnsetIsUnchanged(t *testing.T) {
	reg, host := startTagRegistry(t)
	dA, _ := reg.push("1.0.0", "CHART-A")
	res, err := GetResolved(context.Background(), "oci://"+host+"/test/chart", WithVersion("1.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "oci://" + host + "/test/chart:1.0.0"; res.ResolvedURI != want {
		t.Fatalf("ResolvedURI = %q, want %q", res.ResolvedURI, want)
	}
	if chartText(t, res.Reader) != "CHART-A" || res.ManifestDigest != dA {
		t.Fatal("tag fetch changed")
	}
}
