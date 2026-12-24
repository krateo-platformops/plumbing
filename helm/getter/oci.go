package getter

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"github.com/krateo-platformops/plumbing/dialguard"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

var _ Getter = (*ociGetter)(nil)

// Constants defined by Helm OCI support
const (
	ChartLayerMediaType  = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	LegacyLayerMediaType = "application/tar+gzip" // Fallback for legacy registries
	// ProvLayerMediaType is the layer `helm push` stores a signed chart's .prov in.
	ProvLayerMediaType = "application/vnd.cncf.helm.chart.provenance.v1.prov"
)

// Shared Transport to enable Connection Pooling.
//
// It is dialguard's Transport (core-provider#306 / snowplow#1131): the OCI path carries a chart URL
// from a CompositionDefinition's spec, so it is one of the destinations a user influences. Built by
// dialguard.Transport rather than as a literal with dialguard's dialer, so that on js/wasm it has no
// dial function and requests go through fetch (plumbing#138), as on every other plumbing client.
var sharedTransport = dialguard.Transport()

type ociGetter struct{}

func NewOCIGetter() Getter {
	return &ociGetter{}
}

// ociManifest is a resolved chart reference: the repository client and the manifest it points at.
type ociManifest struct {
	repo      *remote.Repository
	manifest  ocispec.Manifest
	refString string
	// digest is the manifest digest the reference resolved to; its bytes were verified against it.
	digest string
	// manifestBytes are the manifest's bytes as fetched (verified against digest).
	manifestBytes []byte
}

func (g *ociGetter) Get(ctx context.Context, opts GetOptions) (io.Reader, string, error) {
	r, info, err := g.getResolved(ctx, opts)
	return r, info.uri, err
}

// getResolved is Get plus the manifest digest the chart came from.
func (g *ociGetter) getResolved(ctx context.Context, opts GetOptions) (io.Reader, fetchInfo, error) {
	m, err := g.resolveManifest(ctx, opts)
	if err != nil {
		return nil, fetchInfo{}, err
	}
	chartLayerDesc, err := chartLayer(m.manifest)
	if err != nil {
		return nil, fetchInfo{}, err
	}

	if chartLayerDesc.Size > MaxResponseSize {
		return nil, fetchInfo{}, fmt.Errorf("%w: the chart layer of %s, the limit is %d bytes", ErrResponseTooLarge, m.refString, MaxResponseSize)
	}

	// With a pinned Digest the layer is read whole and verified against the manifest's layer
	// descriptor before any byte reaches the caller (bounded by MaxResponseSize, as getSigned). The
	// streaming path below checks only the Docker-Content-Digest header of the response
	// (oras-go registry/remote/repository.go blobStore.Fetch), not the bytes.
	if opts.Digest != "" || opts.ArchiveDigest != "" {
		b, err := content.FetchAll(ctx, m.repo, *chartLayerDesc)
		if err != nil {
			return nil, fetchInfo{}, fmt.Errorf("failed to fetch layer %s: %w", chartLayerDesc.Digest, classifyFetchErr(err, "chart layer", opts.Digest != "" || opts.ArchiveDigest != ""))
		}
		if err := verifyBytesDigest(b, chartLayerDesc.Digest.String(), "chart layer "+chartLayerDesc.Digest.String()); err != nil {
			return nil, fetchInfo{}, err
		}
		// The exact bytes returned are hashed against the archive digest; the layer IS the .tgz.
		if err := verifyArchiveBytes(b, opts.ArchiveDigest); err != nil {
			return nil, fetchInfo{}, err
		}
		return bytes.NewReader(b), fetchInfo{uri: "oci://" + m.refString, manifestDigest: m.digest, manifestBytes: m.manifestBytes}, nil
	}

	// 8. Stream the Layer
	// repo.Fetch returns an io.ReadCloser connected directly to the HTTP response.
	// This does NOT load the chart data into memory. The reader has the size limit too: a
	// registry need not send what its manifest states.
	rc, err := m.repo.Fetch(ctx, *chartLayerDesc)
	if err != nil {
		return nil, fetchInfo{}, fmt.Errorf("failed to start stream for layer %s: %w", chartLayerDesc.Digest, wrapRegistryErr(err))
	}

	return &limitedReadCloser{ReadCloser: rc, left: MaxResponseSize, limit: MaxResponseSize}, fetchInfo{uri: "oci://" + m.refString, manifestDigest: m.digest, manifestBytes: m.manifestBytes}, nil
}

// getSigned reads the chart layer and the provenance layer of ONE manifest, so a tag moved between
// two requests cannot pair a chart with another version's signature. `helm push` uploads the
// .prov as that layer when the chart was packaged with --sign.
func (g *ociGetter) getSigned(ctx context.Context, opts GetOptions) (*signedChart, error) {
	m, err := g.resolveManifest(ctx, opts)
	if err != nil {
		return nil, err
	}
	chartLayerDesc, err := chartLayer(m.manifest)
	if err != nil {
		return nil, err
	}
	var provDesc *ocispec.Descriptor
	for _, layer := range m.manifest.Layers {
		if layer.MediaType == ProvLayerMediaType {
			l := layer
			provDesc = &l
			break
		}
	}
	if provDesc == nil {
		return nil, fmt.Errorf("%w: the manifest of %s has no %s layer (the chart is unsigned)", ErrProvenance, m.refString, ProvLayerMediaType)
	}
	if chartLayerDesc.Size > MaxResponseSize || provDesc.Size > MaxResponseSize {
		return nil, fmt.Errorf("%w: the chart or provenance layer of %s, the limit is %d bytes", ErrResponseTooLarge, m.refString, MaxResponseSize)
	}
	chart, err := content.FetchAll(ctx, m.repo, *chartLayerDesc)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch layer %s: %w", chartLayerDesc.Digest, classifyFetchErr(err, "chart layer", opts.Digest != ""))
	}
	if opts.Digest != "" {
		if err := verifyBytesDigest(chart, chartLayerDesc.Digest.String(), "chart layer "+chartLayerDesc.Digest.String()); err != nil {
			return nil, err
		}
	}
	if err := verifyArchiveBytes(chart, opts.ArchiveDigest); err != nil {
		return nil, err
	}
	prov, err := content.FetchAll(ctx, m.repo, *provDesc)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching the provenance layer of %s: %v", ErrProvenance, m.refString, err)
	}
	name, err := ociChartFileName(chart)
	if err != nil {
		return nil, err
	}
	return &signedChart{chart: chart, prov: prov, fileName: name, resolvedURI: "oci://" + m.refString, manifestDigest: m.digest, manifestBytes: m.manifestBytes}, nil
}

// resolveManifest resolves opts' reference (discovering the latest semver tag when none is given)
// and fetches its manifest.
func (g *ociGetter) resolveManifest(ctx context.Context, opts GetOptions) (*ociManifest, error) {
	if !isOCI(opts.URI) {
		return nil, fmt.Errorf("uri '%s' is not a valid OCI ref", opts.URI)
	}

	if err := checkDigestOption(opts); err != nil {
		return nil, err
	}

	// 1. Prepare URI (remove oci:// prefix)
	refString := strings.TrimPrefix(opts.URI, "oci://")
	if opts.Repo != "" {
		refString = fmt.Sprintf("%s/%s", refString, opts.Repo)
	}

	// A requested Digest decides the reference: name@digest, whatever tag the uri or Version carry.
	if opts.Digest != "" {
		name, _ := splitRefDigest(refString)
		refString = stripTag(name) + "@" + opts.Digest
	}

	// Add tag/version if missing and not using digest
	if opts.Version != "" && !strings.Contains(refString, "@") {
		lastSlash := strings.LastIndex(refString, "/")
		afterLastSlash := refString
		if lastSlash != -1 {
			afterLastSlash = refString[lastSlash:]
		}
		if !strings.Contains(afterLastSlash, ":") {
			refString = fmt.Sprintf("%s:%s", refString, opts.Version)
		}
	}

	// 2. Create Remote Repository
	repo, err := remote.NewRepository(refString)
	if err != nil {
		return nil, fmt.Errorf("invalid repository reference: %w", err)
	}

	registry := repo.Reference.Registry
	repo.PlainHTTP = strings.HasPrefix(strings.ToLower(registry), "localhost") ||
		strings.HasPrefix(strings.ToLower(registry), "127.0.0.1") ||
		strings.HasPrefix(strings.ToLower(registry), "[::1]")

	// 3. Configure Auth Client FIRST (before any registry operations)
	authClient := &auth.Client{
		Client: &http.Client{
			// On js/wasm, fetch would follow a redirect Go never sees; RoundTripper refuses it there
			// (dialguard).
			Transport: dialguard.RoundTripper(getTransport(opts.InsecureSkipVerifyTLS)),
			Timeout:   opts.Timeout,
		},
		Cache: auth.NewCache(),
	}

	// Set credentials if provided
	if opts.Username != "" && opts.Password != "" {
		authClient.Credential = auth.StaticCredential(repo.Reference.Registry, auth.Credential{
			Username: opts.Username,
			Password: opts.Password,
		})
	}

	repo.Client = authClient

	// 4. Now handle version discovery if needed
	reference := repo.Reference.Reference
	if reference == "" || reference == "latest" {
		var tags []string
		err := repo.Tags(ctx, "", func(repoTags []string) error {
			tags = append(tags, repoTags...)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list tags for discovery: %w", wrapRegistryErr(err))
		}

		latest, err := findBestSemverMatch(tags)
		if err != nil {
			return nil, fmt.Errorf("no valid semantic versions found: %w", err)
		}
		reference = latest
		refString = fmt.Sprintf("%s:%s", refString, latest)
	}

	// 5. Resolve Tag -> Descriptor
	desc, err := repo.Resolve(ctx, reference)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve reference %s: %w - %s", refString, classifyFetchErr(err, "manifest", opts.Digest != ""), reference)
	}

	// 6. Download Manifest
	// FetchAll is acceptable here as the manifest is small (KB), so loading it into RAM is safe.
	manifestBytes, err := content.FetchAll(ctx, repo, desc)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch manifest: %w", classifyFetchErr(err, "manifest", opts.Digest != ""))
	}
	if opts.Digest != "" {
		if desc.Digest.String() != opts.Digest {
			return nil, fmt.Errorf("%w: the registry resolved %s to %s", ErrDigestMismatch, opts.Digest, desc.Digest)
		}
		if err := verifyBytesDigest(manifestBytes, opts.Digest, "manifest"); err != nil {
			return nil, err
		}
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse manifest: %w", err)
	}

	return &ociManifest{repo: repo, manifest: manifest, refString: refString, digest: desc.Digest.String(), manifestBytes: manifestBytes}, nil
}

// chartLayer picks the chart's layer from a manifest.
func chartLayer(manifest ocispec.Manifest) (*ocispec.Descriptor, error) {
	for _, layer := range manifest.Layers {
		if layer.MediaType == ChartLayerMediaType || layer.MediaType == LegacyLayerMediaType {
			l := layer // Create local copy for pointer
			return &l, nil
		}
	}
	// Fallback: if there is only one layer, assume it is the chart
	if len(manifest.Layers) == 1 {
		return &manifest.Layers[0], nil
	}
	return nil, fmt.Errorf("chart layer not found in manifest")
}

// getTransport handles secure/insecure TLS while reusing the shared connection pool
func getTransport(insecure bool) http.RoundTripper {
	if insecure {
		// Shallow clone and modify TLS config
		t := sharedTransport.Clone()
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		return retry.NewTransport(t) // ORAS retry wrapper
	}
	return retry.NewTransport(sharedTransport)
}

func findBestSemverMatch(tags []string) (string, error) {
	var versions []*semver.Version
	for _, t := range tags {
		v, err := semver.NewVersion(t)
		if err != nil {
			continue // Skip non-semver tags
		}
		// By default, Helm ignores prereleases
		if v.Prerelease() == "" {
			versions = append(versions, v)
		}
	}

	if len(versions) == 0 {
		return "", fmt.Errorf("no stable semver tags found")
	}

	// Sort versions
	sort.Sort(semver.Collection(versions))

	// Return the last (highest) one
	return versions[len(versions)-1].Original(), nil
}
