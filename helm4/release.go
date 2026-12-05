package helm4

import (
	"errors"
	"fmt"
	"io"

	helm "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/loader"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/release"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
)

// ErrUnsupportedReleaser is returned for a release.Releaser that is not Helm 4's own *v1.Release.
// Helm 4's SDK passes `any` (release.Releaser) everywhere, so the concrete type is a runtime fact.
var ErrUnsupportedReleaser = errors.New("helm4: unsupported release type")

const supportedChartType = "application"

// ToRelease projects a Helm 4 release.Releaser onto plumbing's version-agnostic helm.Release, the
// type consumers already hold, so a consumer takes no direct dependency on Helm's types.
//
// LastDeployed and Deleted are stdlib time.Time in Helm 4 (Info.LastDeployed, Info.Deleted); Helm 3
// wrapped them in its own helm.sh/helm/v3/pkg/time.Time, which plumbing/helm/v3 unwrapped. They land
// in helm.Release.Updated and helm.Release.Deleted unchanged, zero when Helm never set them.
func ToRelease(r release.Releaser) (*helm.Release, error) {
	rel, ok := r.(*releasev1.Release)
	if !ok || rel == nil {
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedReleaser, r)
	}
	out := &helm.Release{
		Name:      rel.Name,
		Namespace: rel.Namespace,
		Revision:  rel.Version,
		Values:    rel.Config,
		Manifest:  rel.Manifest,
	}
	if ch, err := checkCharter(rel.Chart); err == nil && ch.Metadata != nil {
		out.ChartVersion = ch.Metadata.Version
	}
	if rel.Info != nil {
		out.Status = helm.Status(rel.Info.Status)
		out.Updated = rel.Info.LastDeployed
		out.Deleted = rel.Info.Deleted
	}
	for _, h := range rel.Hooks {
		if h == nil {
			continue
		}
		ev := make([]string, 0, len(h.Events))
		for _, e := range h.Events {
			ev = append(ev, string(e))
		}
		out.Hooks = append(out.Hooks, helm.Hook{Name: h.Name, Kind: h.Kind, Path: h.Path, Manifest: h.Manifest, Events: ev})
	}
	return out, nil
}

// checkCharter narrows Helm 4's chart.Charter (an alias of any) to a chart API v2 chart of type
// application. Anything else is refused with ReasonChartAPIUnsupported: Helm 4's loader loads
// `apiVersion: v3` charts without a gate (its type is internal, so it cannot be named here), and a
// type other than application (a library chart) has nothing to install.
func checkCharter(ch chart.Charter) (*chartv2.Chart, error) {
	var c *chartv2.Chart
	switch v := ch.(type) {
	case *chartv2.Chart:
		c = v
	case chartv2.Chart:
		c = &v
	default:
		return nil, refuse(ReasonChartAPIUnsupported, "chart API %T is not chart API v2", ch)
	}
	if c == nil || c.Metadata == nil {
		return nil, refuse(ReasonChartAPIUnsupported, "the chart has no metadata")
	}
	if t := c.Metadata.Type; t != supportedChartType && t != "" {
		return nil, refuse(ReasonChartAPIUnsupported, "chart type mismatch: expected %s, got %s", supportedChartType, t)
	}
	return c, nil
}

// LoadArchive loads a chart archive (.tgz bytes) with Helm 4's loader and checks it with checkCharter.
func LoadArchive(r io.Reader) (chart.Charter, error) {
	ch, err := loader.LoadArchive(r)
	if err != nil {
		return nil, fmt.Errorf("failed to load chart: %w", err)
	}
	if _, err := checkCharter(ch); err != nil {
		return nil, err
	}
	return ch, nil
}

// CheckChart reports whether ch may be installed by this package (ReasonChartAPIUnsupported if not).
func CheckChart(ch chart.Charter) error {
	_, err := checkCharter(ch)
	return err
}

func asV1(r release.Releaser) (*releasev1.Release, error) {
	rel, ok := r.(*releasev1.Release)
	if !ok || rel == nil {
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedReleaser, r)
	}
	return rel, nil
}
