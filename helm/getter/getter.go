package getter

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/krateo-platformops/plumbing/dialguard"
	"io"
	"net/http"
	"strings"
	"time"
)

const MaxResponseSize = 100 * 1024 * 1024 // 100MB

// Getter is an interface to support GET to the specified URI.
type Getter interface {
	// Get file content by url string. It returns the content as a byte slice, the absolute URI (repo+chart+version), and error if any.
	Get(ctx context.Context, opts GetOptions) (io.Reader, string, error)
}

// Get fetches a chart. It returns the chart reader and the resolved URI; GetResolved also returns
// the manifest digest.
func Get(ctx context.Context, uri string, opts ...Option) (io.Reader, string, error) {
	res, err := GetResolved(ctx, uri, opts...)
	if err != nil {
		return nil, "", err
	}
	return res.Reader, res.ResolvedURI, nil
}

// resolvedGetter is implemented by a getter that knows the content digest of what it fetched.
type resolvedGetter interface {
	getResolved(ctx context.Context, opts GetOptions) (io.Reader, fetchInfo, error)
}

// manifestDigestKey is the cache key of the manifest digest stored beside a cached chart.
func manifestDigestKey(key string) string { return key + "\x00manifest-digest" }

// GetResolved is Get that also reports the OCI manifest digest the chart came from (Result). It
// takes the same options; with WithDigest the chart is pinned to that digest and verified.
func GetResolved(ctx context.Context, uri string, opts ...Option) (*Result, error) {
	o := GetOptions{
		URI:     uri,
		Timeout: 60 * time.Second,
	}
	for _, opt := range opts {
		opt(&o)
	}

	// A digest that cannot be honoured is refused before the cache is consulted, so it can neither
	// be answered from an unpinned entry nor silently ignored.
	if err := checkDigestOption(o); err != nil {
		return nil, err
	}

	key := cacheKeyArchive(o.URI, o.Repo, o.Digest, o.ArchiveDigest)
	// A digest request does not depend on Version, so its cache entry does not either.
	cacheVersion := o.Version
	if o.Digest != "" {
		cacheVersion = ""
	}

	// Verify is decided before the cache: a cached chart is returned only after its provenance
	// verifies (getVerified), never straight from the plain cache read below.
	if o.Verify {
		if o.URI == "" {
			return nil, errors.New("URI is required")
		}
		g, err := getterFor(o.URI)
		if err != nil {
			return nil, err
		}
		r, resolved, md, err := getVerified(ctx, g, o, key, cacheVersion)
		if err != nil {
			return nil, err
		}
		return &Result{Reader: r, ResolvedURI: resolved, ManifestDigest: md}, nil
	}

	// Check cache first
	if o.Cache != nil {
		if o.Digest != "" || o.ArchiveDigest != "" {
			// A pinned hit is re-verified on EVERY hit against the digest asked for (pinnedCacheOK),
			// so a cache file altered on disk, or an entry with no manifest beside it, is never
			// served. It is treated as a MISS and refetched, not as an error: the refetch is itself
			// verified against the registry, rewrites the entry, and a damaged cache file then heals
			// instead of failing every request until the TTL expires.
			// ArchiveDigest is re-verified the same way, over the cached bytes themselves: an entry
			// that does not hash to it is not served (a miss, refetched and verified).
			if chart, ok := readCached(o.Cache, key, cacheVersion, MaxResponseSize); ok && verifyArchiveBytes(chart, o.ArchiveDigest) == nil {
				if o.Digest == "" {
					return &Result{Reader: bytes.NewReader(chart), ResolvedURI: o.Version, ManifestDigest: cachedManifestDigest(o, key, cacheVersion)}, nil
				}
				if man, ok := readCached(o.Cache, manifestSidecarKey(key), cacheVersion, 4<<20); ok && pinnedCacheOK(man, chart, o.Digest) {
					return &Result{Reader: bytes.NewReader(chart), ResolvedURI: o.Version, ManifestDigest: o.Digest}, nil
				}
			}
		} else if data, ok := o.Cache.Get(key, cacheVersion); ok {
			return &Result{Reader: data, ResolvedURI: o.Version, ManifestDigest: cachedManifestDigest(o, key, cacheVersion)}, nil
		}
	}

	if o.URI == "" {
		return nil, errors.New("URI is required")
	}
	g, err := getterFor(o.URI)
	if err != nil {
		return nil, err
	}

	var (
		b           io.Reader
		resolvedURI string
		mdigest     string
		mbytes      []byte
	)
	if rg, ok := g.(resolvedGetter); ok {
		var info fetchInfo
		b, info, err = rg.getResolved(ctx, o)
		resolvedURI, mdigest, mbytes = info.uri, info.manifestDigest, info.manifestBytes
	} else {
		b, resolvedURI, err = g.Get(ctx, o)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get %s: %w", o.URI, err)
	}

	if o.Cache != nil {
		if err := o.Cache.Set(key, cacheVersion, b); err != nil {
			return nil, fmt.Errorf("failed to cache %s: %w", o.URI, err)
		}
		// Source reader may own network resources (OCI streams from repo.Fetch).
		// Close it: cache.Set has already drained the bytes onto disk.
		if c, ok := b.(io.Closer); ok {
			_ = c.Close()
		}
		if o.Digest != "" && len(mbytes) > 0 {
			if err := o.Cache.Set(manifestSidecarKey(key), cacheVersion, bytes.NewReader(mbytes)); err != nil {
				return nil, fmt.Errorf("failed to cache %s: %w", o.URI, err)
			}
		}
		if mdigest != "" {
			if err := o.Cache.Set(manifestDigestKey(key), cacheVersion, strings.NewReader(mdigest)); err != nil {
				return nil, fmt.Errorf("failed to cache %s: %w", o.URI, err)
			}
		}
		// Re-open the entry from the cache so the caller receives a fresh,
		// readable stream regardless of whether b was seekable. This avoids the
		// silent empty-stream bug when b is a non-seekable OCI reader.
		cached, ok := o.Cache.Get(key, cacheVersion)
		if !ok {
			return nil, fmt.Errorf("cache evicted right after Set for %s", o.URI)
		}
		return &Result{Reader: cached, ResolvedURI: resolvedURI, ManifestDigest: mdigest}, nil
	}

	return &Result{Reader: b, ResolvedURI: resolvedURI, ManifestDigest: mdigest}, nil
}

// cachedManifestDigest is the manifest digest of a cache hit. A digest request's entry exists only
// because that digest verified, so it is the requested digest; a tag request reads the digest stored
// beside the entry ("" when the entry predates it).
func cachedManifestDigest(o GetOptions, key, cacheVersion string) string {
	if o.Digest != "" {
		return o.Digest
	}
	rc, ok := o.Cache.Get(manifestDigestKey(key), cacheVersion)
	if !ok {
		return ""
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 128))
	if err != nil || validateDigest(string(b)) != nil {
		return ""
	}
	return string(b)
}

// getterFor picks the getter for a chart URI by its scheme and shape.
func getterFor(uri string) (Getter, error) {
	switch {
	case isOCI(uri):
		return &ociGetter{}, nil
	case isTGZ(uri):
		return &tgzGetter{}, nil
	case isHTTP(uri):
		return &repoGetter{}, nil
	}
	return nil, fmt.Errorf("%w: uri '%s'", ErrNoHandler, uri)
}

// cacheKey combines the registry URI with the chart name (Repo) so that two
// requests sharing URI+Version but referencing different charts get distinct
// cache entries. The null byte separator cannot appear in either component.
func cacheKey(uri, repo string) string {
	if repo == "" {
		return uri
	}
	return uri + "\x00" + repo
}

func fetch(ctx context.Context, opts GetOptions) (io.Reader, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URI, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create http request for uri %s: %w", opts.URI, err)
	}

	// Always set credentials on initial request
	if opts.Username != "" && opts.Password != "" {
		req.SetBasicAuth(opts.Username, opts.Password)
	}

	client := newHTTPClient(opts)

	// Strip credentials on cross-domain redirects unless PassCredentialsAll is true
	if !opts.PassCredentialsAll {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) > 0 && !sameOrigin(via[0].URL.String(), req.URL.String()) {
				req.Header.Del("Authorization")
			}
			return nil
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch %s: %w", opts.URI, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{URL: redactURL(opts.URI), StatusCode: resp.StatusCode, Status: resp.Status}
	}

	body, err := readLimited(resp.Body, resp.ContentLength, MaxResponseSize)
	if err != nil {
		return nil, fmt.Errorf("failed to read body of %s: %w", redactURL(opts.URI), err)
	}

	// Convert to *bytes.Reader to allow Seeking (ReadAt, Seek)
	return bytes.NewReader(body), nil
}

// ErrResponseTooLarge is returned for a chart or index larger than MaxResponseSize, from every source.
// With an OCI chart asked for by tag alone it can also come from reading the chart, when the registry
// sends more than its manifest states. Asking again doesn't help.
var ErrResponseTooLarge = errors.New("response too large")

// maxInitialBuffer is the most readLimited allocates before a byte has arrived.
const maxInitialBuffer = 1 << 20

// readLimited reads r whole, or fails with ErrResponseTooLarge when it holds more than limit bytes:
// a body cut off at the limit would only fail later, as a damaged archive. stated is the length the
// server states (Content-Length, -1 when it states none): enough to refuse a body, never a reason
// to allocate for it, since nothing of it need ever arrive.
func readLimited(r io.Reader, stated, limit int64) ([]byte, error) {
	if stated > limit {
		return nil, fmt.Errorf("%w: %d bytes, the limit is %d", ErrResponseTooLarge, stated, limit)
	}
	var buf bytes.Buffer
	if stated > 0 {
		// bytes.MinRead more, so that a body as long as stated is read without growing again.
		buf.Grow(int(min(stated+bytes.MinRead, maxInitialBuffer)))
	}
	n, err := buf.ReadFrom(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, limit)
	}
	return buf.Bytes(), nil
}

// limitedReadCloser streams at most limit bytes and fails with ErrResponseTooLarge when more arrive.
// io.LimitReader would end with io.EOF there, and the chart would be cut off without an error.
type limitedReadCloser struct {
	io.ReadCloser
	left  int64 // bytes still allowed, -1 once more than limit arrived
	limit int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.left < 0 {
		return 0, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, l.limit)
	}
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1] // one more than allowed, to tell the end from too much
	}
	n, err := l.ReadCloser.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n - 1, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, l.limit)
	}
	return n, err
}

func newHTTPClient(opts GetOptions) *http.Client {
	// THIS TRANSPORT HAD NO DialContext AT ALL, so it used the zero-value dialer and nothing
	// constrained the destination — on the path that fetches a chart from a URL written in a
	// CompositionDefinition's spec, which is core-provider#306's primary path. The guarded dialer
	// is installed here rather than a field being added to the old literal, so the omission cannot
	// recur silently.
	transport := dialguard.Transport()
	transport.DisableCompression = true

	if opts.InsecureSkipVerifyTLS {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	}

	return &http.Client{
		// On js/wasm, fetch would follow a redirect without CheckRedirect's credential strip
		// below; RoundTripper refuses it there (dialguard).
		Transport: dialguard.RoundTripper(transport),
		Timeout:   opts.Timeout,
	}
}
func isOCI(url string) bool {
	return strings.HasPrefix(url, "oci://")
}
