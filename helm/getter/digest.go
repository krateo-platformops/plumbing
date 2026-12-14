package getter

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
)

// digestPattern is the only digest GetOptions.Digest accepts: sha256, 64 lowercase hex digits.
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// validateDigest refuses a digest that is not sha256:<64 lowercase hex>.
func validateDigest(d string) error {
	if !digestPattern.MatchString(d) {
		return fmt.Errorf("%w: %q is not sha256:<64 lowercase hex digits>", ErrInvalidDigest, d)
	}
	return nil
}

// checkDigestOption is what Get and every getter run first when GetOptions.Digest is set: the digest
// must be well formed, the URI must be an OCI reference (a digest has no meaning for a chart repository
// or a .tgz URL, and silently ignoring it would return an unpinned chart to a caller that asked for a
// pinned one), and a URI that already carries a digest must carry the same one.
func checkDigestOption(opts GetOptions) error {
	if opts.ArchiveDigest != "" {
		if err := validateArchiveDigest(opts.ArchiveDigest); err != nil {
			return err
		}
	}
	if opts.Digest == "" {
		return nil
	}
	if err := validateDigest(opts.Digest); err != nil {
		return err
	}
	if !isOCI(opts.URI) {
		return fmt.Errorf("%w: uri '%s'", ErrDigestUnsupported, redactURL(opts.URI))
	}
	_, uriDigest := splitRefDigest(strings.TrimPrefix(ociRefWithRepo(opts), "oci://"))
	if uriDigest != "" && uriDigest != opts.Digest {
		return fmt.Errorf("%w: the uri pins %s and Digest is %s", ErrDigestConflict, uriDigest, opts.Digest)
	}
	return nil
}

// validateArchiveDigest refuses an archive digest that is not sha256:<64 lowercase hex>.
func validateArchiveDigest(d string) error {
	if !digestPattern.MatchString(d) {
		return fmt.Errorf("%w: %w: %q is not sha256:<64 lowercase hex digits>", ErrInvalidArchiveDigest, ErrInvalidDigest, d)
	}
	return nil
}

// verifyArchiveBytes checks that b, the exact bytes about to be returned, hash to want. A no-op when
// want is empty.
func verifyArchiveBytes(b []byte, want string) error {
	if want == "" {
		return nil
	}
	sum := sha256.Sum256(b)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != want {
		return &ArchiveDigestMismatchError{Expected: want, Actual: got, What: "chart archive"}
	}
	return nil
}

// verifyArchiveReader reads r whole (bounded by MaxResponseSize), verifies it against
// opts.ArchiveDigest and returns the bytes as a fresh reader; nothing is returned on mismatch. With no
// ArchiveDigest r is returned untouched.
func verifyArchiveReader(r io.Reader, opts GetOptions) (io.Reader, error) {
	if opts.ArchiveDigest == "" {
		return r, nil
	}
	b, err := io.ReadAll(io.LimitReader(r, MaxResponseSize+1))
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read chart archive: %w", err)
	}
	if int64(len(b)) > MaxResponseSize {
		return nil, fmt.Errorf("chart archive exceeds %d bytes", MaxResponseSize)
	}
	if err := verifyArchiveBytes(b, opts.ArchiveDigest); err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

// indexDigestMatches reports whether the repository index's digest for a chart version agrees with
// the requested archive digest. Helm writes the index digest as bare hex; "sha256:<hex>" is accepted
// too. Case is NOT folded: an uppercase index digest differs from the (lowercase) request.
func indexDigestMatches(indexDigest, archiveDigest string) bool {
	return strings.TrimPrefix(indexDigest, "sha256:") == strings.TrimPrefix(archiveDigest, "sha256:")
}

// ociRefWithRepo is the uri with opts.Repo appended, as resolveManifest builds the reference.
func ociRefWithRepo(opts GetOptions) string {
	if opts.Repo != "" {
		return fmt.Sprintf("%s/%s", opts.URI, opts.Repo)
	}
	return opts.URI
}

// splitRefDigest splits "name[:tag][@digest]" into name[:tag] and the digest ("" when absent).
func splitRefDigest(ref string) (name, digest string) {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, ""
}

// stripTag removes a ":tag" from the last path segment of name; a ":" before the last "/" is a
// registry port and stays.
func stripTag(name string) string {
	slash := strings.LastIndex(name, "/")
	if c := strings.LastIndex(name, ":"); c > slash {
		return name[:c]
	}
	return name
}

// verifyBytesDigest is the getter's own check that b hashes to want. oras-go already verifies what
// content.FetchAll returns against the descriptor (content/reader.go ReadAll), and the descriptor of a
// digest reference is built from the digest the caller asked for; this check does not rely on either
// holding, so the guarantee stays with plumbing rather than with a library's internals.
func verifyBytesDigest(b []byte, want, what string) error {
	sum := sha256.Sum256(b)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != want {
		return fmt.Errorf("%w: %s hashes to %s, want %s", ErrDigestMismatch, what, got, want)
	}
	return nil
}

// classifyFetchErr turns oras-go's digest-mismatch failures into ErrDigestMismatch, and ONLY for a
// pinned request (pinned = GetOptions.Digest is set): a tag request has no digest it could mismatch, so
// its errors pass through untouched and a tag request never returns ErrDigestMismatch.
//
// oras reports a body that does not hash to the descriptor with sentinels (content.ErrMismatchedDigest,
// content.ErrTrailingData) and a Docker-Content-Digest header that disagrees with the requested digest
// (registry/remote/repository.go generateDescriptor and verifyContentDigest) only as text.
// io.ErrUnexpectedEOF (a truncated read) is deliberately NOT a mismatch: it is a transport failure, the
// bytes read were never wrong, and a caller should retry it.
func classifyFetchErr(err error, what string, pinned bool) error {
	if err == nil {
		return nil
	}
	if !pinned {
		return wrapRegistryErr(err)
	}
	// The text match below is pinned by TestDigest_TamperedRegistryIsErrDigestMismatch, case "manifest
	// header names another digest": it fails if oras-go rewords this message.
	if errors.Is(err, content.ErrMismatchedDigest) || errors.Is(err, content.ErrTrailingData) ||
		strings.Contains(err.Error(), "digest mismatch in Docker-Content-Digest") {
		return fmt.Errorf("%w: %s: %v", ErrDigestMismatch, what, err)
	}
	return wrapRegistryErr(err)
}

// fetchInfo is what a getter reports besides the chart reader.
type fetchInfo struct {
	uri            string // the resolved URI
	manifestDigest string
	manifestBytes  []byte // the manifest as fetched; cached beside a pinned chart so a hit can be re-verified
}

// manifestSidecarKey is the cache key of the manifest bytes stored beside a digest-pinned chart.
func manifestSidecarKey(key string) string { return key + "\x00manifest" }

// pinnedCacheOK re-verifies a cached chart for a digest-pinned request, rooted in the digest the
// caller asked for rather than in anything the cache says about itself: the cached manifest must hash
// to pin, and the cached chart must be the layer that manifest describes (size and sha256). A missing
// manifest (an entry written before this check, or one whose sidecar was lost) is NOT trusted.
func pinnedCacheOK(manifest, chart []byte, pin string) bool {
	if len(manifest) == 0 || len(chart) == 0 {
		return false
	}
	if verifyBytesDigest(manifest, pin, "cached manifest") != nil {
		return false
	}
	var m ocispec.Manifest
	if json.Unmarshal(manifest, &m) != nil {
		return false
	}
	l, err := chartLayer(m)
	if err != nil || l.Size != int64(len(chart)) {
		return false
	}
	return verifyBytesDigest(chart, l.Digest.String(), "cached chart") == nil
}

// readCached reads a cache entry fully, bounded; ok is false when it is absent or unreadable.
func readCached(c interface {
	Get(uri, version string) (io.ReadCloser, bool)
}, key, version string, limit int64) ([]byte, bool) {
	rc, ok := c.Get(key, version)
	if !ok {
		return nil, false
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, false
	}
	return b, true
}

// cacheKeyDigest is cacheKey plus the requested digest. With no digest it is cacheKey exactly, so
// every existing entry keeps its key; with one, the key differs from any tag request of the same
// uri, so a tag-cached chart can never answer a digest request and the reverse.
func cacheKeyDigest(uri, repo, digest string) string {
	k := cacheKey(uri, repo)
	if digest == "" {
		return k
	}
	return k + "\x00digest\x00" + digest
}

// cacheKeyArchive is cacheKeyDigest plus the requested archive digest; with none it is cacheKeyDigest
// exactly, so existing entries keep their key.
func cacheKeyArchive(uri, repo, digest, archive string) string {
	k := cacheKeyDigest(uri, repo, digest)
	if archive == "" {
		return k
	}
	return k + "\x00archive\x00" + archive
}

// Result is what GetResolved returns: the chart and what it resolved to.
type Result struct {
	// Reader streams the chart archive.
	Reader io.Reader
	// ResolvedURI is the same value Get returns as its second result.
	ResolvedURI string
	// ManifestDigest is the sha256 digest of the OCI manifest the chart came from, for an OCI chart
	// (empty for a non-OCI chart). With GetOptions.Digest it equals that digest, verified. For a tag
	// request it is the digest the tag resolved to, which core-provider-style callers can record and
	// later pass back as Digest. A tag request answered from the cache returns the digest stored with
	// the entry; an entry written before this existed has none, and ManifestDigest is then empty.
	ManifestDigest string
}
