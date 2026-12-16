package getter

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/krateo-platformops/plumbing/helm/getter/repo"
)

var _ Getter = (*repoGetter)(nil)

type repoGetter struct{}

func (g *repoGetter) Get(ctx context.Context, opts GetOptions) (io.Reader, string, error) {
	if err := checkDigestOption(opts); err != nil {
		return nil, "", err
	}
	newopts, err := g.resolve(ctx, opts)
	if err != nil {
		return nil, "", err
	}
	dat, err := fetch(ctx, newopts)
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch chart from url %s: %w", newopts.URI, err)
	}
	dat, err = verifyArchiveReader(dat, newopts)
	if err != nil {
		return nil, "", err
	}
	return dat, newopts.URI, nil
}

// getSigned resolves the chart in the repository index and fetches it with the .prov beside it.
func (g *repoGetter) getSigned(ctx context.Context, opts GetOptions) (*signedChart, error) {
	if err := checkDigestOption(opts); err != nil {
		return nil, err
	}
	newopts, err := g.resolve(ctx, opts)
	if err != nil {
		return nil, err
	}
	return fetchSignedHTTP(ctx, newopts, newopts.URI)
}

// resolve reads the repository's index.yaml and returns the options that fetch the chart: its
// absolute URL, name and version, with opts' credentials and TLS settings.
func (g *repoGetter) resolve(ctx context.Context, opts GetOptions) (GetOptions, error) {
	if !isHTTP(opts.URI) {
		return GetOptions{}, fmt.Errorf("%w: uri '%s'", ErrInvalidRepoRef, opts.URI)
	}

	bufReader, err := fetch(ctx, GetOptions{
		URI:                   fmt.Sprintf("%s/index.yaml", opts.URI),
		InsecureSkipVerifyTLS: opts.InsecureSkipVerifyTLS,
		Username:              opts.Username,
		Password:              opts.Password,
		PassCredentialsAll:    opts.PassCredentialsAll,
	})
	if err != nil {
		return GetOptions{}, fmt.Errorf("failed to fetch index.yaml from repo: %w", err)
	}

	idx, err := repo.Load(bufReader, opts.URI, opts.Logging)
	if err != nil {
		return GetOptions{}, fmt.Errorf("failed to load index.yaml from repo: %w", err)
	}

	res, err := idx.Get(opts.Repo, opts.Version)
	if err != nil {
		if repo.IsNotFound(err) {
			err = &indexNotFoundError{err: err}
		}
		return GetOptions{}, fmt.Errorf("failed to get chart %s@%s from index: %w", opts.Repo, opts.Version, err)
	}
	if len(res.URLs) == 0 {
		return GetOptions{}, fmt.Errorf("no package url found in index @ %s/%s", res.Name, res.Version)
	}

	chartUrlStr := res.URLs[0]
	u, err := url.Parse(chartUrlStr)
	if err != nil {
		return GetOptions{}, fmt.Errorf("invalid chart url: %w", err)
	}

	// If the URL is relative, resolve it against the base repository URI
	if !u.IsAbs() {
		// Use URLJoin helper for proper path joining
		joined, err := repo.URLJoin(opts.URI, chartUrlStr)
		if err != nil {
			return GetOptions{}, fmt.Errorf("failed to join chart URL: %w", err)
		}
		u, err = url.Parse(joined)
		if err != nil {
			return GetOptions{}, fmt.Errorf("invalid joined chart URL: %w", err)
		}
	}

	// Final validation: Ensure we have a valid absolute URI with a scheme
	if u.Scheme == "" || u.Host == "" {
		return GetOptions{}, fmt.Errorf("invalid chart url: %s", u.String())
	}

	// The index's digest for the selected version, when it has one, must agree with the requested
	// archive digest; the bytes are checked as well after the download (verifyArchiveReader).
	if opts.ArchiveDigest != "" && res.Digest != "" && !indexDigestMatches(res.Digest, opts.ArchiveDigest) {
		return GetOptions{}, &ArchiveDigestMismatchError{Expected: opts.ArchiveDigest, Actual: res.Digest, What: "index.yaml digest"}
	}

	chartOpts := GetOptions{
		ArchiveDigest:         opts.ArchiveDigest,
		URI:                   u.String(),
		Version:               res.Version,
		Repo:                  res.Name,
		InsecureSkipVerifyTLS: opts.InsecureSkipVerifyTLS,
		Username:              opts.Username,
		Password:              opts.Password,
		PassCredentialsAll:    opts.PassCredentialsAll,
	}
	// The index names the chart's URL, so it decides where the download goes: the repo's
	// credentials follow only if that URL may receive them. Every later request for this chart
	// (the chart itself, its .prov) is built from chartOpts.
	if !mayPassCredentials(opts.URI, chartOpts.URI, opts.PassCredentialsAll) {
		chartOpts.Username, chartOpts.Password = "", ""
	}
	return chartOpts, nil
}

// mayPassCredentials reports whether credentials configured for repoURI may be sent to target:
// only when both have the same origin, or when passAll is set (Helm's --pass-credentials).
func mayPassCredentials(repoURI, target string, passAll bool) bool {
	return passAll || sameOrigin(repoURI, target)
}

// sameOrigin reports whether two URLs share scheme, host and port, default ports normalised
// (https 443, http 80) and the scheme and host compared case-insensitively. An unparsable URL
// or one without a host is never the same origin.
func sameOrigin(a, b string) bool {
	oa, ok := originOf(a)
	if !ok {
		return false
	}
	ob, ok := originOf(b)
	return ok && oa == ob
}

func originOf(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port, true
}

func isHTTP(uri string) bool {
	return strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")
}
