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
)

// HTTPStatusError is returned (possibly wrapped with %w by outer layers) when the http getter
// receives a non-200 response, including for index.yaml. Consumers classify it with errors.As:
//
//	var se *getter.HTTPStatusError
//	if errors.As(err, &se) && se.StatusCode == http.StatusServiceUnavailable { ... }
//
// StatusCode is the status of the final response, after redirects. URL has no userinfo; Error()
// keeps the message text the getter has always produced.
type HTTPStatusError struct {
	// URL is the requested URL with any userinfo (user:password@) removed.
	URL string
	// StatusCode is the HTTP status code of the final response.
	StatusCode int
	// Status is the response's status line text, e.g. "503 Service Unavailable".
	Status string

	// raw is the URL as requested, used only to keep Error() byte-identical to the message
	// before this type existed.
	raw string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("failed to fetch %s : %s", e.raw, e.Status)
}

// redactURL removes userinfo from a URL; an unparsable URL is replaced by a placeholder, so no credential can survive.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid url>"
	}
	u.User = nil
	return u.String()
}
