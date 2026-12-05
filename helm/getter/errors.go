package getter

import (
	"errors"
	"fmt"
	"net/url"
)

var (
	// ErrNoHandler is returned when no suitable getter is found for the URL scheme.
	ErrNoHandler = errors.New("no handler found for url")

	// ErrFetchFailed is a generic error for download failures.
	ErrFetchFailed = errors.New("fetch failed")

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
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("failed to fetch %s : %s", e.URL, e.Status)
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
