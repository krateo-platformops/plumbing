package engine

import (
	"context"
	"fmt"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"helm.sh/helm/v4/pkg/action"
	helmchart "helm.sh/helm/v4/pkg/chart"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	helmrelease "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"helm.sh/helm/v4/pkg/storage"
)

const (
	suppportedChartType = "application"
)

func (c *client) loadChart(ctx context.Context, chartRef string, opts []getter.Option) (*chart.Chart, error) {
	chartReader, _, err := getter.Get(ctx, chartRef, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to get chart from %s: %w", chartRef, err)
	}

	ch, err := loader.LoadArchive(chartReader)
	if err != nil {
		return nil, fmt.Errorf("failed to load chart: %w", err)
	}

	return ch, nil
}

func (c *client) checkDependencies(ctx context.Context, ch *chart.Chart, chartRef string, cfg *helmconfig.ActionConfig) (*chart.Chart, error) {
	if ch.Metadata.Dependencies == nil {
		return ch, nil
	}

	deps := make([]helmchart.Dependency, 0, len(ch.Metadata.Dependencies))
	for _, d := range ch.Metadata.Dependencies {
		deps = append(deps, d)
	}
	if err := action.CheckDependencies(ch, deps); err != nil {
		if !cfg.DependencyUpdate {
			return nil, fmt.Errorf("missing dependencies: %w", err)
		}
		// Reload chart with updated dependencies
		reloaded, err := c.loadChart(ctx, chartRef, c.buildGetterOpts(cfg))
		if err != nil {
			return nil, fmt.Errorf("failed to reload chart after dependency update: %w", err)
		}
		return reloaded, nil
	}
	return ch, nil
}

func checkChartType(ch *chart.Chart) error {
	if ch.Metadata.Type != suppportedChartType && ch.Metadata.Type != "" {
		return fmt.Errorf("chart type mismatch: expected %s, got %s", suppportedChartType, ch.Metadata.Type)
	}
	return nil
}

// v1Release is the one shape of release this package works with: Helm 4 hands releases over as an interface.
// Nil stays nil. Another type is an error, never a release that looks empty.
func v1Release(r helmrelease.Releaser) (*release.Release, error) {
	switch v := r.(type) {
	case nil:
		return nil, nil
	case *release.Release:
		return v, nil
	case release.Release:
		return &v, nil
	}
	return nil, fmt.Errorf("unsupported release type %T", r)
}

// lastRelease and releaseHistory read the storage in this package's shape of release; history is sorted by revision.
func lastRelease(store *storage.Storage, name string) (*release.Release, error) {
	r, err := store.Last(name)
	if err != nil {
		return nil, err
	}
	return v1Release(r)
}

func releaseHistory(store *storage.Storage, name string) ([]*release.Release, error) {
	list, err := store.History(name)
	if err != nil {
		return nil, err
	}
	out := make([]*release.Release, 0, len(list))
	for _, r := range list {
		v, err := v1Release(r)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, v)
		}
	}
	releaseutil.SortByRevision(out)
	return out, nil
}

func isDryRun(s action.DryRunStrategy) bool {
	return s == action.DryRunClient || s == action.DryRunServer
}

func toWrapperRelease(rel *release.Release) *helmconfig.Release {
	r := &helmconfig.Release{
		Name:         rel.Name,
		Namespace:    rel.Namespace,
		Revision:     rel.Version,
		ChartVersion: rel.Chart.Metadata.Version,
		Status:       helmconfig.Status(rel.Info.Status),
		Values:       rel.Config,
		Manifest:     rel.Manifest,
	}
	if rel.Info != nil {
		r.Updated = rel.Info.LastDeployed
		r.Deleted = rel.Info.Deleted // the uninstall's start (core-provider#497)
	}
	// Hooks are carried because helm keeps them OUT of Manifest, so a consumer reading only
	// Manifest cannot see them (core-provider#311: no RBAC was ever generated for a hook object,
	// which made a pre-delete hook's uninstall impossible). Projected into plumbing's own Hook so
	// a consumer does not take a direct dependency on helm's release package.
	//
	// Events are copied rather than aliased: helm's HookEvent is a distinct string type, and
	// returning it would put helm in a consumer's import graph for a field they read as text.
	for _, h := range rel.Hooks {
		if h == nil {
			continue
		}
		ev := make([]string, 0, len(h.Events))
		for _, e := range h.Events {
			ev = append(ev, string(e))
		}
		r.Hooks = append(r.Hooks, helmconfig.Hook{
			Name:     h.Name,
			Kind:     h.Kind,
			Path:     h.Path,
			Manifest: h.Manifest,
			Events:   ev,
		})
	}
	return r
}
