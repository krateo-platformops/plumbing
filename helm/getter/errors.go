package getter

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

var (
	// ErrNoHandler is returned when no suitable getter is found for the URL scheme.
	ErrNoHandler = errors.New("no handler found for url")

	// ErrFetchFailed is a generic error for download failures.
	//
	// Deprecated: never returned; classify with ErrChartNotFound, ErrUnauthorized or HTTPStatusError.
	ErrFetchFailed = errors.New("fetch failed")

	// ErrChartNotFound is matched with errors.Is when the chart or version the caller asked for does
	// not exist: http 404 (on the .tgz or on index.yaml); an OCI 404 or error code MANIFEST_UNKNOWN,
	// NAME_UNKNOWN or BLOB_UNKNOWN; a repository index.yaml that loads but has no entry for the chart
	// name or for the requested version. Transient causes (5xx, 429, timeouts, DNS and connection
	// errors) never match. The typed status errors stay available through errors.As
	// (*HTTPStatusError, and *errcode.ErrorResponse from oras-go), and Error() text is unchanged.
	//
	// A provenance failure (a missing or forbidden .prov, over http or in an OCI manifest) classifies
	// only as ErrProvenance, never as ErrChartNotFound or ErrUnauthorized: the chart is present and
	// only its verification failed. The OCI provenance-layer fetch formats the oras error with %v
	// into ErrProvenance, deliberately dropping its type for that reason.
	ErrChartNotFound = errors.New("chart not found")

	// ErrUnauthorized is matched with errors.Is when the registry or repository refused the caller's
	// credentials or access: http 401 or 403; an OCI 401, 403 or error code UNAUTHORIZED or DENIED.
	// Transient causes never match. The typed status errors stay available through errors.As
	// (*HTTPStatusError, and *errcode.ErrorResponse from oras-go), and Error() text is unchanged.
	ErrUnauthorized = errors.New("chart fetch unauthorized")

	// ErrInvalidRepoRef is returned when a repo URL is malformed.
	ErrInvalidRepoRef = errors.New("invalid repo reference")

	// ErrProvenance is returned when Verify is set and the chart's provenance cannot be fetched or
	// does not verify: no .prov, a signature by no key in the keyring, or a chart whose sha256 is
	// not the signed one (plumbing#72).
	ErrProvenance = errors.New("chart provenance verification failed")

	// ErrNoKeyring is returned when Verify is set without a keyring.
	ErrNoKeyring = errors.New("chart provenance verification requested without a keyring")

	// ErrInvalidDigest is returned when GetOptions.Digest is not sha256:<64 lowercase hex digits>.
	ErrInvalidDigest = errors.New("invalid chart digest")

	// ErrDigestConflict is returned when GetOptions.Digest is set and the URI already pins a
	// different digest (uri@sha256:...).
	ErrDigestConflict = errors.New("chart digest conflicts with the digest in the uri")

	// ErrDigestMismatch is returned when GetOptions.Digest is set and the registry served a manifest
	// or chart layer whose bytes do not hash to the digest they were requested (or declared) by.
	ErrDigestMismatch = errors.New("chart digest mismatch")

	// ErrInvalidArchiveDigest is returned when GetOptions.ArchiveDigest is not sha256:<64 lowercase
	// hex digits. It also matches ErrInvalidDigest.
	ErrInvalidArchiveDigest = errors.New("invalid chart archive digest")

	// ErrArchiveDigestMismatch is matched with errors.Is when GetOptions.ArchiveDigest is set and the
	// chart archive bytes (or the repository index's digest for them) do not hash to it. It also
	// matches ErrDigestMismatch, so callers that classify digest mismatches see it as one; it is
	// distinct from the manifest/layer mismatch, which does not match it. Use errors.As to
	// *ArchiveDigestMismatchError for the expected and actual digests.
	ErrArchiveDigestMismatch = errors.New("chart archive digest mismatch")

	// ErrDigestUnsupported is returned when GetOptions.Digest is set on a non-OCI uri (chart
	// repository or .tgz URL), which has no content digest to verify; the digest is refused, not ignored.
	ErrDigestUnsupported = errors.New("chart digest is supported only for oci:// uris")
)

// HTTPStatusError is returned (possibly wrapped with %w by outer layers) when the http getter
// receives a non-200 response, including for index.yaml. Consumers classify it with errors.As:
//
//	var se *getter.HTTPStatusError
//	if errors.As(err, &se) && se.StatusCode == http.StatusServiceUnavailable { ... }
//
// StatusCode is the status of the final response, after redirects. URL has no userinfo; Error()
// keeps the message text the getter has always produced, except that userinfo is removed.
type HTTPStatusError struct {
	// URL is the requested URL with any userinfo (user:password@) removed.
	URL string
	// StatusCode is the HTTP status code of the final response.
	StatusCode int
	// Status is the response's status line text, e.g. "503 Service Unavailable".
	Status string

	// provenance is set only by the .prov fetch: a missing or forbidden .prov is a provenance failure
	// (ErrProvenance), never "chart not found" or "unauthorized", so Is matches neither sentinel.
	provenance bool
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("failed to fetch %s : %s", e.URL, e.Status)
}

// Is makes a 404 match ErrChartNotFound and a 401 or 403 match ErrUnauthorized; every other status
// matches neither. A status from the .prov fetch matches neither either. errors.As to *HTTPStatusError is
// unaffected.
func (e *HTTPStatusError) Is(target error) bool {
	if e.provenance {
		return false
	}
	switch target {
	case ErrChartNotFound:
		return e.StatusCode == http.StatusNotFound
	case ErrUnauthorized:
		return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
	}
	return false
}

// indexNotFoundError is the index lookup's "no entry for the chart name or version". Its text is the
// original's; it matches ErrChartNotFound and unwraps to the original.
type indexNotFoundError struct{ err error }

func (e *indexNotFoundError) Error() string        { return e.err.Error() }
func (e *indexNotFoundError) Unwrap() error        { return e.err }
func (e *indexNotFoundError) Is(target error) bool { return target == ErrChartNotFound }

// registryError wraps an oras-go failure that means not-found or unauthorized. Error() is the
// original's text, Unwrap returns it (errors.As still finds *errcode.ErrorResponse), and Is maps it.
type registryError struct {
	err      error
	notFound bool
}

func (e *registryError) Error() string { return e.err.Error() }
func (e *registryError) Unwrap() error { return e.err }
func (e *registryError) Is(target error) bool {
	if target == ErrChartNotFound {
		return e.notFound
	}
	if target == ErrUnauthorized {
		return !e.notFound
	}
	return false
}

// wrapRegistryErr wraps err when it is an OCI not-found (404, MANIFEST_UNKNOWN, NAME_UNKNOWN,
// BLOB_UNKNOWN, or oras-go's errdef.ErrNotFound for a bodiless 404) or unauthorized (401, 403,
// UNAUTHORIZED, DENIED); any other error, 5xx and 429 included, is returned as it is.
func wrapRegistryErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errdef.ErrNotFound) {
		return &registryError{err: err, notFound: true}
	}
	var er *errcode.ErrorResponse
	if !errors.As(err, &er) {
		return err
	}
	switch er.StatusCode {
	case http.StatusNotFound:
		return &registryError{err: err, notFound: true}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &registryError{err: err}
	}
	for _, e := range er.Errors {
		switch e.Code {
		case errcode.ErrorCodeManifestUnknown, errcode.ErrorCodeNameUnknown, errcode.ErrorCodeBlobUnknown:
			return &registryError{err: err, notFound: true}
		case errcode.ErrorCodeUnauthorized, errcode.ErrorCodeDenied:
			return &registryError{err: err}
		}
	}
	return err
}

// redactURL removes userinfo from a URL; an unparsable URL is replaced by a placeholder, so no credential can survive.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	if u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// ArchiveDigestMismatchError is returned when the chart archive does not match GetOptions.ArchiveDigest.
// Expected is the digest the caller asked for; Actual is what the bytes hash to, or, when What names
// the repository index, the digest the index carries.
type ArchiveDigestMismatchError struct {
	// Expected is the requested archive digest (sha256:<hex>).
	Expected string
	// Actual is the digest the archive bytes hash to (or the index's digest, see What).
	Actual string
	// What says what was compared: "chart archive" or "index.yaml digest".
	What string
}

func (e *ArchiveDigestMismatchError) Error() string {
	return fmt.Sprintf("%s: %s is %s, want %s", ErrArchiveDigestMismatch, e.What, e.Actual, e.Expected)
}

// Is makes the error match ErrArchiveDigestMismatch and, as the same family, ErrDigestMismatch.
func (e *ArchiveDigestMismatchError) Is(target error) bool {
	return target == ErrArchiveDigestMismatch || target == ErrDigestMismatch
}
