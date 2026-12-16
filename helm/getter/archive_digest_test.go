package getter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/krateo-platformops/plumbing/helm/getter/cache"
)

func archiveSum(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// malformedArchiveDigests are strings WithArchiveDigest must refuse: uppercase hex, too short, too
// long, no prefix, another algorithm, a trailing space.
func malformedArchiveDigests(good string) []string {
	hexpart := strings.TrimPrefix(good, "sha256:")
	return []string{
		"sha256:" + strings.ToUpper(hexpart),
		"sha256:" + hexpart[:63],
		"sha256:" + hexpart + "0",
		hexpart,
		"sha512:" + hexpart,
		good + " ",
	}
}

func wantArchiveMismatch(t *testing.T, r io.Reader, err error, want, got string) {
	t.Helper()
	if r != nil {
		t.Fatalf("bytes were returned alongside the error %v", err)
	}
	var am *ArchiveDigestMismatchError
	if !errors.As(err, &am) {
		t.Fatalf("err = %v, want *ArchiveDigestMismatchError", err)
	}
	if !errors.Is(err, ErrArchiveDigestMismatch) || !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("err %v must match ErrArchiveDigestMismatch and ErrDigestMismatch", err)
	}
	if am.Expected != want || (got != "" && am.Actual != got) {
		t.Fatalf("expected/actual = %s / %s, want %s / %s", am.Expected, am.Actual, want, got)
	}
}

func wantMalformed(t *testing.T, r io.Reader, err error) {
	t.Helper()
	if r != nil {
		t.Fatal("bytes were returned for a malformed digest")
	}
	if !errors.Is(err, ErrInvalidArchiveDigest) || !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("err = %v, want ErrInvalidArchiveDigest (and ErrInvalidDigest)", err)
	}
}

func TestArchiveDigest_ManifestDigestStaysOCIOnly(t *testing.T) {
	good := archiveSum([]byte("x"))
	srv := serve(t, map[string][]byte{"/c-1.0.0.tgz": []byte("x")})
	if _, _, err := Get(context.Background(), srv.URL+"/c-1.0.0.tgz", WithDigest(good)); !errors.Is(err, ErrDigestUnsupported) {
		t.Fatalf("WithDigest on a .tgz: %v, want ErrDigestUnsupported", err)
	}
	if _, _, err := Get(context.Background(), srv.URL+"/c-1.0.0.tgz", WithArchiveDigest(good)); err != nil {
		t.Fatalf("WithArchiveDigest on a .tgz: %v", err)
	}
}

func TestArchiveDigest_TGZ(t *testing.T) {
	chart := gz("CHART-TGZ")
	srv := serve(t, map[string][]byte{"/c-1.0.0.tgz": chart})
	uri := srv.URL + "/c-1.0.0.tgz"
	good := archiveSum(chart)

	t.Run("correct", func(t *testing.T) {
		b, err := getBytes(t, uri, WithArchiveDigest(good))
		if err != nil || !bytes.Equal(b, chart) {
			t.Fatalf("got %v, %v", len(b), err)
		}
	})
	t.Run("wrong", func(t *testing.T) {
		wrong := archiveSum([]byte("other"))
		r, _, err := Get(context.Background(), uri, WithArchiveDigest(wrong))
		wantArchiveMismatch(t, r, err, wrong, good)
		// the getter itself, not only Get
		gr, _, err := (&tgzGetter{}).Get(context.Background(), GetOptions{URI: uri, ArchiveDigest: wrong})
		wantArchiveMismatch(t, gr, err, wrong, good)
	})
	t.Run("malformed", func(t *testing.T) {
		for _, d := range malformedArchiveDigests(good) {
			r, _, err := Get(context.Background(), uri, WithArchiveDigest(d))
			wantMalformed(t, r, err)
		}
	})
}

// repoIndexServer serves a chart repository whose index carries indexDigest ("" = no digest field).
func repoIndexServer(t *testing.T, chart []byte, indexDigest string) *httptest.Server {
	t.Helper()
	dig := ""
	if indexDigest != "" {
		dig = "      digest: " + indexDigest + "\n"
	}
	index := "apiVersion: v1\nentries:\n  mychart:\n    - name: mychart\n      version: 0.1.0\n" + dig + "      urls: [charts/mychart-0.1.0.tgz]\n"
	return serve(t, map[string][]byte{"/index.yaml": []byte(index), "/charts/mychart-0.1.0.tgz": chart})
}

func TestArchiveDigest_Repo(t *testing.T) {
	chart := gz("CHART-REPO")
	good := archiveSum(chart)
	hexGood := strings.TrimPrefix(good, "sha256:")
	repoGet := func(uri string, opts ...Option) (io.Reader, error) {
		r, _, err := Get(context.Background(), uri, append([]Option{WithRepo("mychart"), WithVersion("0.1.0")}, opts...)...)
		return r, err
	}

	t.Run("correct, index has a bare-hex digest", func(t *testing.T) {
		r, err := repoGet(repoIndexServer(t, chart, hexGood).URL, WithArchiveDigest(good))
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(r); !bytes.Equal(b, chart) {
			t.Fatal("wrong bytes")
		}
	})
	t.Run("correct, index digest sha256-prefixed", func(t *testing.T) {
		if _, err := repoGet(repoIndexServer(t, chart, good).URL, WithArchiveDigest(good)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("correct, index has no digest: the bytes decide", func(t *testing.T) {
		if _, err := repoGet(repoIndexServer(t, chart, "").URL, WithArchiveDigest(good)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("wrong, index has none", func(t *testing.T) {
		wrong := archiveSum([]byte("other"))
		r, err := repoGet(repoIndexServer(t, chart, "").URL, WithArchiveDigest(wrong))
		wantArchiveMismatch(t, r, err, wrong, good)
	})
	t.Run("index digest differs from the request: refused naming both", func(t *testing.T) {
		other := strings.Repeat("ab", 32)
		r, err := repoGet(repoIndexServer(t, chart, other).URL, WithArchiveDigest(good))
		wantArchiveMismatch(t, r, err, good, other)
		if !strings.Contains(err.Error(), good) || !strings.Contains(err.Error(), other) {
			t.Fatalf("error must name both digests: %v", err)
		}
	})
	t.Run("index digest agrees but the bytes do not: refused on the bytes", func(t *testing.T) {
		claimed := archiveSum([]byte("claimed"))
		r, err := repoGet(repoIndexServer(t, chart, strings.TrimPrefix(claimed, "sha256:")).URL, WithArchiveDigest(claimed))
		wantArchiveMismatch(t, r, err, claimed, good)
	})
	t.Run("malformed", func(t *testing.T) {
		srv := repoIndexServer(t, chart, hexGood)
		for _, d := range malformedArchiveDigests(good) {
			r, err := repoGet(srv.URL, WithArchiveDigest(d))
			wantMalformed(t, r, err)
		}
	})
}

func TestArchiveDigest_OCI(t *testing.T) {
	t.Run("tag request", func(t *testing.T) {
		reg, host := startTagRegistry(t)
		_, ld := reg.push("1.0.0", "CHART-A")
		uri := "oci://" + host + "/test/chart"
		r, _, err := Get(context.Background(), uri, WithVersion("1.0.0"), WithArchiveDigest(ld))
		if err != nil {
			t.Fatal(err)
		}
		if chartText(t, r) != "CHART-A" {
			t.Fatal("wrong chart")
		}
		wrong := archiveSum([]byte("other"))
		r, _, err = Get(context.Background(), uri, WithVersion("1.0.0"), WithArchiveDigest(wrong))
		wantArchiveMismatch(t, r, err, wrong, ld)
		for _, d := range malformedArchiveDigests(ld) {
			r, _, err = Get(context.Background(), uri, WithVersion("1.0.0"), WithArchiveDigest(d))
			wantMalformed(t, r, err)
		}
	})

	t.Run("both digests set, each wrong separately", func(t *testing.T) {
		reg, host := startTagRegistry(t)
		mA, lA := reg.push("1.0.0", "CHART-A")
		_, lB := reg.push("2.0.0", "CHART-B")
		uri := "oci://" + host + "/test/chart"
		r, err := GetResolved(context.Background(), uri, WithDigest(mA), WithArchiveDigest(lA))
		if err != nil || chartText(t, r.Reader) != "CHART-A" {
			t.Fatalf("both right: %v", err)
		}
		// archive wrong (B's layer), manifest right
		res, err := GetResolved(context.Background(), uri, WithDigest(mA), WithArchiveDigest(lB))
		if res != nil {
			t.Fatal("bytes returned")
		}
		wantArchiveMismatch(t, nil, err, lB, lA)
		// manifest wrong: the registry lies about the manifest bytes; the archive digest is right
		reg.tamperManifest = func(d string) []byte {
			b := bytes.Clone(reg.manifests[d])
			b[len(b)-2] ^= 1
			return b
		}
		res, err = GetResolved(context.Background(), uri, WithDigest(mA), WithArchiveDigest(lA))
		if res != nil || !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("manifest wrong: res=%v err=%v, want ErrDigestMismatch", res, err)
		}
		var am *ArchiveDigestMismatchError
		if errors.As(err, &am) {
			t.Fatalf("a manifest mismatch must not be an archive mismatch: %v", err)
		}
	})

	t.Run("layer bytes the registry alters under the right descriptor", func(t *testing.T) {
		reg, host := startTagRegistry(t)
		_, lA := reg.push("1.0.0", "CHART-A")
		reg.tamperBlob = func(d string) []byte {
			b := bytes.Clone(reg.blobs[d])
			b[len(b)-1] ^= 1
			return b
		}
		r, _, err := Get(context.Background(), "oci://"+host+"/test/chart", WithVersion("1.0.0"), WithArchiveDigest(lA))
		if r != nil || !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("r=%v err=%v, want ErrDigestMismatch and no bytes", r, err)
		}
	})
}

// countingServer serves body at path and counts requests.
func countingServer(t *testing.T, path string, body *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		_, _ = w.Write(body.Load().([]byte))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestArchiveDigest_Cache(t *testing.T) {
	chart := gz("CHART-CACHED")
	good := archiveSum(chart)
	newCache := func(t *testing.T) (*cache.DiskCache, string) {
		dir := t.TempDir()
		c, err := cache.NewDiskCache(cache.WithDir(dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Stop)
		return c, dir
	}
	get := func(t *testing.T, uri string, c *cache.DiskCache, d string) ([]byte, error) {
		return getBytes(t, uri, WithCache(c), WithArchiveDigest(d))
	}

	t.Run("hit with the right digest is served without a fetch", func(t *testing.T) {
		var body atomic.Value
		body.Store(chart)
		srv, n := countingServer(t, "/c-1.0.0.tgz", &body)
		c, _ := newCache(t)
		uri := srv.URL + "/c-1.0.0.tgz"
		if b, err := get(t, uri, c, good); err != nil || !bytes.Equal(b, chart) {
			t.Fatalf("first: %v", err)
		}
		if b, err := get(t, uri, c, good); err != nil || !bytes.Equal(b, chart) || n.Load() != 1 {
			t.Fatalf("second: err=%v fetches=%d, want a hit (1 fetch)", err, n.Load())
		}
	})

	t.Run("poisoned entry is not served; refetched and healed", func(t *testing.T) {
		var body atomic.Value
		body.Store(chart)
		srv, n := countingServer(t, "/c-1.0.0.tgz", &body)
		c, dir := newCache(t)
		uri := srv.URL + "/c-1.0.0.tgz"
		if _, err := get(t, uri, c, good); err != nil {
			t.Fatal(err)
		}
		files, _ := cacheFiles(t, dir)
		if len(files) != 1 {
			t.Fatalf("want one cache file, got %d", len(files))
		}
		os.WriteFile(files[0], gz("EVIL"), 0o644)
		b, err := get(t, uri, c, good)
		if err != nil || !bytes.Equal(b, chart) {
			t.Fatalf("poisoned entry served: %v %q", err, b)
		}
		if n.Load() != 2 {
			t.Fatalf("a poisoned entry must be a miss: %d fetches, want 2", n.Load())
		}
		if _, err := get(t, uri, c, good); err != nil || n.Load() != 2 {
			t.Fatalf("not healed: err=%v fetches=%d", err, n.Load())
		}
	})

	t.Run("poisoned entry and a source that serves wrong bytes: error, never the cache", func(t *testing.T) {
		var body atomic.Value
		body.Store(chart)
		srv, _ := countingServer(t, "/c-1.0.0.tgz", &body)
		c, dir := newCache(t)
		uri := srv.URL + "/c-1.0.0.tgz"
		if _, err := get(t, uri, c, good); err != nil {
			t.Fatal(err)
		}
		files, _ := cacheFiles(t, dir)
		os.WriteFile(files[0], gz("EVIL"), 0o644)
		body.Store(gz("EVIL"))
		if b, err := get(t, uri, c, good); !errors.Is(err, ErrArchiveDigestMismatch) || b != nil {
			t.Fatalf("err=%v bytes=%d, want ErrArchiveDigestMismatch", err, len(b))
		}
	})

	t.Run("an entry cached without the option cannot answer a request with it", func(t *testing.T) {
		var body atomic.Value
		body.Store(gz("UNPINNED"))
		srv, _ := countingServer(t, "/c-1.0.0.tgz", &body)
		c, _ := newCache(t)
		uri := srv.URL + "/c-1.0.0.tgz"
		if _, err := getBytes(t, uri, WithCache(c)); err != nil {
			t.Fatal(err)
		}
		if _, err := get(t, uri, c, good); !errors.Is(err, ErrArchiveDigestMismatch) {
			t.Fatalf("err=%v, want ErrArchiveDigestMismatch", err)
		}
	})

	t.Run("OCI with both digests: a poisoned layer is not served", func(t *testing.T) {
		reg, host := startTagRegistry(t)
		mA, lA := reg.push("1.0.0", "CHART-A")
		c, dir := newCache(t)
		uri := "oci://" + host + "/test/chart"
		get := func() (string, error) {
			res, err := GetResolved(context.Background(), uri, WithCache(c), WithDigest(mA), WithArchiveDigest(lA))
			if err != nil {
				return "", err
			}
			return chartText(t, res.Reader), nil
		}
		if s, err := get(); err != nil || s != "CHART-A" {
			t.Fatal(err)
		}
		chartFiles, _ := cacheFiles(t, dir)
		os.WriteFile(chartFiles[0], gz("EVIL"), 0o644)
		if s, err := get(); err != nil || s != "CHART-A" {
			t.Fatalf("poisoned OCI entry served %q (%v)", s, err)
		}
	})
}

// Archive verification composes with provenance: both apply when both are requested.
func TestArchiveDigest_ComposesWithVerify(t *testing.T) {
	owner, stranger := newSigner(t, "owner"), newSigner(t, "stranger")
	chart := chartTgz(t, "mychart", "0.1.0", "a")
	prov := owner.sign(t, chart, "mychart-0.1.0.tgz")
	srv := serve(t, map[string][]byte{"/mychart-0.1.0.tgz": chart, "/mychart-0.1.0.tgz.prov": prov})
	uri := srv.URL + "/mychart-0.1.0.tgz"
	good := archiveSum(chart)
	wrong := archiveSum([]byte("other"))

	if _, err := getBytes(t, uri, WithVerify(owner.keyring), WithArchiveDigest(good)); err != nil {
		t.Fatalf("control, both right: %v", err)
	}
	if _, err := getBytes(t, uri, WithVerify(owner.keyring), WithArchiveDigest(wrong)); !errors.Is(err, ErrArchiveDigestMismatch) {
		t.Fatalf("right signature, wrong archive digest: %v", err)
	}
	if _, err := getBytes(t, uri, WithVerify(stranger.keyring), WithArchiveDigest(good)); !errors.Is(err, ErrProvenance) {
		t.Fatalf("wrong keyring, right archive digest: %v", err)
	}
	// cache: a hit under Verify is re-checked against both
	c, err := cache.NewDiskCache(cache.WithDir(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	if _, err := getBytes(t, uri, WithCache(c), WithVerify(owner.keyring), WithArchiveDigest(good)); err != nil {
		t.Fatal(err)
	}
	if _, err := getBytes(t, uri, WithCache(c), WithVerify(owner.keyring), WithArchiveDigest(good)); err != nil {
		t.Fatalf("verified hit: %v", err)
	}
	if _, err := getBytes(t, uri, WithCache(c), WithVerify(stranger.keyring), WithArchiveDigest(good)); !errors.Is(err, ErrProvenance) {
		t.Fatalf("a hit must still be provenance-verified: %v", err)
	}
	// OCI, signed
	reg := ociRegistry(t, map[string][]byte{ChartLayerMediaType: chart, ProvLayerMediaType: prov})
	ouri := "oci://" + strings.TrimPrefix(reg.URL, "http://") + "/charts/mychart"
	if _, err := getBytes(t, ouri, WithVersion("0.1.0"), WithVerify(owner.keyring), WithArchiveDigest(good)); err != nil {
		t.Fatalf("oci both right: %v", err)
	}
	if _, err := getBytes(t, ouri, WithVersion("0.1.0"), WithVerify(owner.keyring), WithArchiveDigest(wrong)); !errors.Is(err, ErrArchiveDigestMismatch) {
		t.Fatalf("oci wrong archive digest under Verify: %v", err)
	}
}

func TestArchiveDigest_UnsetIsUnchanged(t *testing.T) {
	if cacheKeyArchive("u", "r", "d", "") != cacheKeyDigest("u", "r", "d") {
		t.Fatal("with no archive digest the cache key must be unchanged")
	}
	if cacheKeyArchive("u", "r", "", "sha256:a") == cacheKeyArchive("u", "r", "", "sha256:b") {
		t.Fatal("cache keys must differ by archive digest")
	}
	var _ = fmt.Sprint
}
