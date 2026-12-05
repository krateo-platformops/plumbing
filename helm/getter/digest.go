package getter

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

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

// classifyFetchErr turns oras-go's digest-mismatch failures into ErrDigestMismatch. oras reports a
// body that does not hash to the descriptor (content.ErrMismatchedDigest, ErrTrailingData) with
// sentinels, and a Docker-Content-Digest header that disagrees with the requested digest
// (registry/remote/repository.go generateDescriptor and verifyContentDigest) only as text.
func classifyFetchErr(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, content.ErrMismatchedDigest) || errors.Is(err, content.ErrTrailingData) || errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(err.Error(), "digest mismatch in Docker-Content-Digest") {
		return fmt.Errorf("%w: %s: %v", ErrDigestMismatch, what, err)
	}
	return err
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
