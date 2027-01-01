package engine

import (
	"context"
	"errors"
	"fmt"
	"github.com/krateo-platformops/plumbing/kubeutil/content"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter/cache"
	"github.com/krateo-platformops/plumbing/helm4"
	"github.com/krateo-platformops/plumbing/helm4/engine/tracer"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/kube"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
)

// IsRESTMappingMiss reports whether err is a "the REST mapper does not know this kind" failure.
// helm surfaces it while building the manifest as a stringified "no matches for kind ... ensure CRDs
// are installed first" / "resource mapping not found", so both the typed error (when %w-wrapped) and
// helm's stringified form are matched.
//
// IT DOES NOT DISTINGUISH A TRANSIENT MISS FROM A PERMANENT ONE, and a caller that needs to must
// establish that separately. Two different situations produce the identical error:
//
//   - the CRD EXISTS but is not yet in the discovery cache — transient, and what this detector was
//     written for: a composition CRD created moments earlier in the same bootstrap wedges the whole
//     render until the mapper is reset
//   - the CRD IS NOT SERVED AT ALL — permanent until someone installs it, where a reset accomplishes
//     nothing and a retry loops forever
//
// Inside this package the ambiguity is harmless: the only use is deciding whether resetting the
// mapper and retrying ONCE is worth attempting, and that is the right action for both cases. A
// caller that turns this into a verdict — an HTTP status, a condition on a resource, an alert —
// needs more than this function returns. A client built WithCachedClients has already had its one
// reset-and-retry by the time it sees the error; a client built WithCRDInformer has its mapper reset
// on CRD arrival instead, so a miss that survives either mechanism is evidence of absence rather
// than staleness. Neither fact is visible here.
//
// Exported for krateo-platformops/core-provider#265, where chart-inspector returns 500/InternalError
// for a blueprint referencing an unserved kind. Exported rather than copied because a second
// strings.Contains over helm's wording in another repository would drift from this one silently.
func IsRESTMappingMiss(err error) bool {
	if err == nil {
		return false
	}
	if meta.IsNoMatchError(err) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "no matches for kind") ||
		strings.Contains(s, "resource mapping not found") ||
		strings.Contains(s, "ensure CRDs are installed first")
}

var _ helmconfig.Client = (*client)(nil)

type client struct {
	settings   *cli.EnvSettings
	namespace  string
	restConfig *rest.Config
	cache      *cache.DiskCache
	// h4 enforces what no operation may leave out: server-side apply under one field manager, an explicit
	// wait and timeout (helm4/enforce.go).
	h4     *helm4.Client
	h4opts []helm4.Option
	// defaultTimeout is WithDefaultTimeout's; zero: every operation has to bring its own.
	defaultTimeout time.Duration
	// logHandler receives Helm's own log and this package's debug lines.
	logHandler        slog.Handler
	debugLog          debugLog
	cachedClients     *CachedClients
	crdInformerCancel context.CancelFunc
	// mappingRetryObserver is WithMappingRetryObserver's fn; nil observes nothing.
	mappingRetryObserver func(ctx context.Context, r MappingRetry)
	// dryRun is set only on the copy Reconcile makes for UpgradeConfig.WriteNothing
	// (writeNothingClient): its restConfig sends every non-read request as a dry run, and this log
	// collects the admission denials those dry runs met.
	dryRun *dryRunLog
	// reads is set only on the copy Reconcile makes for the part of a pass that finds out what to do.
	reads *passReads
}

type ClientOption func(*client) error

// NewClient returns a client for cfg.
func NewClient(cfg *rest.Config, opts ...ClientOption) (*client, error) {
	settings := cli.New()

	// Default configuration
	c := &client{
		settings:   settings,
		namespace:  settings.Namespace(),
		restConfig: cfg,
		logHandler: slog.DiscardHandler,
	}
	c.debugLog = debugLogTo(c.logHandler)

	// Apply functional options
	for _, opt := range opts {
		if err := opt(c); err != nil {
			return nil, err
		}
	}

	c.restConfig = droppingRefusedNulls(c.restConfig)

	var err error
	if c.h4, err = helm4.NewClient(c.restConfig, c.h4opts...); err != nil {
		return nil, err
	}

	// Sanity check: fail fast at construction if the storage driver / discovery
	// can't be initialized. The actionConfig itself is discarded; every operation
	// builds its own via newActionConfig to keep the client safe under concurrency.
	probe := action.NewConfiguration(action.ConfigurationSetLogger(c.logHandler))
	driver := os.Getenv("HELM_DRIVER")
	var probeGetter *RESTClientGetter
	if c.cachedClients != nil {
		probeGetter = NewRESTClientGetterWithCachedClients(c.namespace, nil, c.restConfig, c.cachedClients)
	} else {
		probeGetter = NewRESTClientGetter(c.namespace, nil, c.restConfig)
	}
	if err := probe.Init(probeGetter, c.namespace, driver); err != nil {
		return nil, fmt.Errorf("failed to init action config: %w", err)
	}

	return c, nil
}

// WithNamespace sets a custom namespace for the client.
func WithNamespace(ns string) ClientOption {
	return func(c *client) error {
		c.namespace = ns
		c.settings.SetNamespace(ns)
		return nil
	}
}

// WithCache initializes a disk cache with the provided options.
func WithCache(opts ...cache.Option) ClientOption {
	return func(c *client) error {
		dCache, err := cache.NewDiskCache(opts...)
		if err != nil {
			return fmt.Errorf("failed to create cache: %w", err)
		}
		c.cache = dCache
		return nil
	}
}

// WithLogger sends Helm's own log and this package's debug lines to h. Without it both are discarded.
func WithLogger(h slog.Handler) ClientOption {
	return func(c *client) error {
		if h == nil {
			h = slog.DiscardHandler
		}
		c.logHandler = h
		c.debugLog = debugLogTo(h)
		return nil
	}
}

// WithApply passes options to the layer that enforces how objects are applied. helm4.WithFieldManager is
// REQUIRED: there is no default name (helm4.ErrFieldManagerRequired).
func WithApply(opts ...helm4.Option) ClientOption {
	return func(c *client) error {
		c.h4opts = append(c.h4opts, opts...)
		return nil
	}
}

// WithDefaultTimeout is the time limit of an operation whose config names none.
func WithDefaultTimeout(d time.Duration) ClientOption {
	return func(c *client) error {
		if d <= 0 {
			return helm4.ErrTimeoutRequired
		}
		c.defaultTimeout = d
		return nil
	}
}

// debugLog is a line for somebody who looks closely; it goes to the log handler at level Debug.
type debugLog func(format string, v ...any)

func debugLogTo(h slog.Handler) debugLog {
	l := slog.New(h)
	return func(format string, v ...any) {
		if l.Enabled(context.Background(), slog.LevelDebug) {
			l.Debug(fmt.Sprintf(format, v...))
		}
	}
}

// WithCachedClients makes this client reuse a caller-supplied discovery client and RESTMapper
// instead of building its own.
//
// WHY THIS EXISTS. Without it, a client whose cachedClients is nil falls to the uncached
// RESTClientGetter, whose ToRESTMapper builds a fresh DeferredDiscoveryRESTMapper — a full API
// discovery of every group, version and resource in the cluster. A caller that constructs a client
// per unit of work therefore pays that discovery per unit of work.
//
// Measured in krateo-core-provider#202: the composition-dynamic-controller builds two clients per
// Observe and reconciles every 60s, so a controller managing NOTHING spent ~38s of every 60s and
// allocated 5.19 TB over 16 hours, ~45% of it in NewDiscoveryRESTMapper. WithCRDInformer did
// populate cachedClients, but created them per client, so the cache died with the client — and it
// additionally starts a CRD informer goroutine, which is a cost the caller may not want.
//
// Build the CachedClients once per process with NewCachedClients and pass the same pointer to
// every client. Sharing is safe: DeferredDiscoveryRESTMapper guards its delegate with a mutex, and the
// memory-cached discovery client is likewise synchronised.
//
// Freshness is preserved without the informer: EVERY operation that resolves kinds — Install,
// Upgrade, Uninstall, Rollback — goes through retryOnStaleMapping, which calls
// cachedClients.mapper.Reset() and retries once when a lookup proves the cache stale. That is the
// targeted invalidation: it fires exactly when a kind actually fails to resolve, rather than on
// every CRD event in the cluster.
//
// Sharing a process-lifetime mapper is what makes staleness possible here at all — without it each
// operation built its own discovery and was fresh by accident — so the recovery MUST cover the same
// surface as the sharing. It previously covered only Install, and an umbrella chart reconciled via
// Upgrade failed on `no matches for kind` for the process's lifetime against CRDs that were already
// serving the requested versions. If you add an operation that resolves kinds, route it through
// retryOnStaleMapping, and give it its own test: a suite that exercises only Install stays green
// while every other operation is broken.
func WithCachedClients(cc *CachedClients) ClientOption {
	return func(c *client) error {
		if cc == nil {
			return fmt.Errorf("WithCachedClients: cached clients must not be nil")
		}
		c.cachedClients = cc
		return nil
	}
}

// WithCRDInformer enables automatic discovery cache invalidation when CustomResourceDefinitions change.
// This is useful for applications that need to handle dynamic CRD registration.
// The informer will start watching CRDs and reset the discovery cache on Add, Delete, a spec change,
// or a change in a CRD's served state (Established / NamesAccepted status, acceptedNames,
// storedVersions).
//
// also are further caches the same informer resets, after the RESTMapper, on the same events, so a
// caller with a second cache of its own does not need a duplicate CRD informer. Every Reset runs on
// the informer's goroutine and must be safe concurrently with the caller's own use of the cache. A nil
// entry is refused here, at construction, with an error. Also a variadic final parameter rather than a
// separate option: the informer starts inside this option, so an option applied later would be missed.
// Existing WithCRDInformer(cfg, d) calls compile unchanged.
func WithCRDInformer(cfg *rest.Config, resyncTime time.Duration, also ...interface{ Reset() }) ClientOption {
	return func(c *client) error {
		for i, inv := range also {
			if isNilInvalidator(inv) {
				return fmt.Errorf("WithCRDInformer: invalidator %d is nil", i)
			}
		}

		// Create cached clients if not already created
		if c.cachedClients == nil {
			cachedClients, err := NewCachedClients(cfg)
			if err != nil {
				return fmt.Errorf("failed to create cached clients: %w", err)
			}
			c.cachedClients = &cachedClients
		}

		// Create a new context for the informer
		ctx, cancel := context.WithCancel(context.Background())
		c.crdInformerCancel = cancel

		// Initialize the API extensions client
		apiExtCli, err := apiextclient.NewForConfig(cfg)
		if err != nil {
			cancel()
			return fmt.Errorf("failed to create API extensions client: %w", err)
		}

		crdInformer := NewCRDInformer(resyncTime, apiExtCli, invalidatorSet(append([]interface{ Reset() }{c.cachedClients.mapper}, also...)), c.debugLog)
		if err := crdInformer.Start(ctx); err != nil {
			cancel()
			return fmt.Errorf("failed to start CRD informer: %w", err)
		}

		return nil
	}
}

func (c *client) Close() error {
	// Stop the CRD informer if it was started
	if c.crdInformerCancel != nil {
		c.crdInformerCancel()
	}

	if c.cache != nil {
		c.cache.Stop()
	}
	return nil
}

// withRestConfig is c for one operation against cfg. Everything that asks the server uses cfg: the writes and the
// check of the fields. What c remembers about its own server doesn't count there. The mapper of
// WithCachedClients stays, as under Helm 3.
func (c *client) withRestConfig(cfg *rest.Config) *client {
	own := *c
	own.restConfig = droppingRefusedNulls(cfg)
	if c.cachedClients != nil {
		cached := *c.cachedClients
		cached.applied, cached.checked, cached.schemas = &appliedObjects{}, &checkedRenders{}, &helm4.Schemas{}
		own.cachedClients = &cached
	}
	return &own
}

func (c *client) Install(ctx context.Context, releaseName string, chartRef string, cfg *helmconfig.InstallConfig) (*helmconfig.OperationResult, error) {
	if cfg == nil {
		cfg = &helmconfig.InstallConfig{}
	}
	if cfg.ActionConfig == nil {
		cfg.ActionConfig = &helmconfig.ActionConfig{}
	}

	namespace := c.namespace
	if cfg.Namespace != "" {
		namespace = cfg.Namespace
	}

	if cfg.RestConfig != nil {
		c = c.withRestConfig(cfg.RestConfig)
	}

	var rel *helmconfig.Release
	obs := writeObserver{release: releaseName, namespace: namespace}
	err := c.retryOnStaleMapping(ctx, "install", namespace, c.restConfig, cfg.ActionConfig,
		func(ac *action.Configuration) error {
			obs.attach(c, ac)
			var e error
			rel, e = c.install(ctx, namespace, releaseName, chartRef, cfg, ac)
			return e
		})
	return obs.result(rel, content.Keys{}, nil), err
}

// retryOnStaleMapping builds an action.Configuration, runs op, and — if op fails because the REST
// mapper does not know a kind yet — resets the shared discovery cache and runs op ONCE more
// against a freshly built configuration.
//
// EVERY operation that resolves kinds against the cluster must go through this, not just Install.
// With WithCachedClients the mapper lives for the whole PROCESS, so a kind or version registered
// after it warmed is invisible until something proves the cache stale. Before shared clients each
// operation built its own discovery and was therefore fresh by accident; the sharing is what makes
// staleness reachable at all, so the recovery has to cover the same surface as the sharing.
//
// This was a real outage, not a hypothetical: Install had this recovery and Upgrade did not, so an
// umbrella chart reconciled via Upgrade failed with `no matches for kind "X" in version "Y"` on
// kinds whose CRDs served exactly those versions, identically on every reconcile, for the lifetime
// of the process. The doc comment on WithCachedClients claimed the client "already calls
// cachedClients.mapper.Reset() when an operation fails on a REST-mapping miss" — true of Install
// and false of everything else.
//
// Reactive by design: it invalidates when a lookup PROVES the cache stale, rather than depending on
// a CRD watch staying healthy. A watch that silently degrades (lost RBAC, dropped connection)
// reintroduces exactly this failure with no signal.
//
// On a retry the ORIGINAL error is preferred when rebuilding the configuration fails, because the
// mapping miss describes the actual problem and the rebuild failure is incidental to recovering.
func (c *client) retryOnStaleMapping(
	ctx context.Context,
	operation string,
	namespace string,
	restCfg *rest.Config,
	actionCfg *helmconfig.ActionConfig,
	op func(ac *action.Configuration) error,
) error {
	ac, err := c.newActionConfig(ctx, namespace, restCfg, actionCfg)
	if err != nil {
		return err
	}
	err = op(ac)
	if err == nil || c.cachedClients == nil || !IsRESTMappingMiss(err) {
		return err
	}
	c.cachedClients.mapper.Reset()
	c.reads.forget()
	r := newMappingRetry(operation, err)
	ac2, rebuildErr := c.newActionConfig(ctx, namespace, restCfg, actionCfg)
	if rebuildErr != nil {
		r.Outcome = MappingRetryRebuildFailed
		c.reportMappingRetry(ctx, r)
		return err
	}
	retryErr := op(ac2)
	r.Outcome = retryOutcome(retryErr)
	c.reportMappingRetry(ctx, r)
	return retryErr
}

func (c *client) Upgrade(ctx context.Context, releaseName, chartRef string, cfg *helmconfig.UpgradeConfig) (*helmconfig.OperationResult, error) {
	if cfg == nil {
		cfg = &helmconfig.UpgradeConfig{}
	}
	if cfg.ActionConfig == nil {
		cfg.ActionConfig = &helmconfig.ActionConfig{}
	}

	// Chart loading and validation do not resolve kinds against the cluster, so they stay outside
	// the retry — re-downloading and re-checking a chart on a mapping miss would be waste.
	chart, err := c.loadChart(ctx, chartRef, c.buildGetterOpts(cfg.ActionConfig))
	if err != nil {
		return nil, fmt.Errorf("failed to load chart: %w", err)
	}

	if err := checkChartType(chart); err != nil {
		return nil, fmt.Errorf("chart type check failed: %w", err)
	}

	chart, err = c.checkDependencies(ctx, chart, chartRef, cfg.ActionConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to check dependencies: %w", err)
	}

	// Same classification as Install (#325), and OUTSIDE the retry on purpose: schema validation
	// resolves nothing against the cluster, so a stale RESTMapper cannot affect its answer and
	// re-running it per attempt would be waste. That is the same reasoning the comment above gives
	// for keeping chart loading and validation outside the retry. SkipSchemaValidation skips it
	// with helm's own (plumbing#72): the caller asked for no values-schema check at all.
	if !cfg.SkipSchemaValidation {
		if err := validateValuesSchema(chart, cfg.Values); err != nil {
			return nil, err
		}
	}

	var rel *release.Release
	obs := writeObserver{release: releaseName, namespace: c.namespace}
	err = c.retryOnStaleMapping(ctx, "upgrade", c.namespace, c.restConfig, cfg.ActionConfig,
		func(ac *action.Configuration) error {
			obs.attach(c, ac)
			// The upgrade client AND the render's checks are rebuilt per attempt, deliberately. The
			// checks close over ac.KubeClient, which carries the RESTMapper — so reusing a
			// client built from the previous configuration would retry against the very mapper the
			// reset was meant to replace, and the retry would fail identically while appearing to
			// have happened.
			upgradeClient := action.NewUpgrade(ac)
			if e := c.applyUpgradeConfig(ctx, upgradeClient, c.namespace, cfg); e != nil {
				return e
			}
			render := c.ownRender(cfg.PostRenderer, ac.KubeClient, cfg.ActionConfig)

			// core-provider#640: the revision stores what this upgrade applied, not its render. A dry
			// run writes no revision and applies nothing, so it gets no record; nor does a client that can
			// only send dry runs (WriteNothing).
			var record *upgradeRecord
			if !isDryRun(upgradeClient.DryRunStrategy) && c.dryRun == nil {
				var perr error
				if record, perr = c.prepareUpgradeRecord(releaseName, c.namespace, ac); perr != nil {
					return fmt.Errorf("upgrade failed: %w", perr)
				}
			}

			if e := render.attachTo(ac, chart); e != nil {
				return e
			}
			ri, e := upgradeClient.RunWithContext(ctx, releaseName, chart, cfg.Values)
			r, re := v1Release(ri)
			if re != nil {
				return errors.Join(e, re)
			}
			if e == nil {
				e = render.finish(r)
			}
			if record != nil {
				record.finish(r)
			}
			if e != nil {
				if operationInProgress(e) {
					return fmt.Errorf("upgrade failed: %w: %w", helmconfig.ErrOperationInProgress, e)
				}
				// Wrapped with %w so IsRESTMappingMiss still sees the typed NoKindMatchError, and
				// so the caller's message is unchanged from before this retry existed.
				return fmt.Errorf("upgrade failed: %w", helm4.WrapApplyError(classifyTemplateExecution(e)))
			}
			rel = r
			return nil
		})
	var wrapped *helmconfig.Release
	if rel != nil {
		wrapped = toWrapperRelease(rel)
	}
	// A failed upgrade still returns what it wrote: helm's update continues past per-object errors,
	// so some children may have changed even though the operation failed.
	return obs.result(wrapped, contentKeysOf(cfg), nil), err
}

func (c *client) Uninstall(ctx context.Context, releaseName string, cfg *helmconfig.UninstallConfig) (*helmconfig.OperationResult, error) {
	// Uninstall resolves kinds to delete the release's resources, so it can hit a stale mapper too.
	obs := writeObserver{release: releaseName, namespace: c.namespace}
	var rel *release.Release
	var manifest kube.ResourceList
	err := c.retryOnStaleMapping(ctx, "uninstall", c.namespace, c.restConfig, nil,
		func(ac *action.Configuration) error {
			obs.attach(c, ac).awaitChildDeletes = cfg.Wait
			cmd := action.NewUninstall(ac)
			if err := c.applyUninstallConfig(ctx, cmd, cfg); err != nil {
				return err
			}
			resp, err := cmd.Run(releaseName)
			if resp != nil && resp.Release != nil {
				r, rerr := v1Release(resp.Release)
				if rerr != nil {
					return errors.Join(err, rerr)
				}
				rel = r
				// The release's children, to name the ones helm kept: those with the keep policy, and those
				// whose live object no longer carries this release's ownership (Helm 4 leaves them).
				// Built with the attempt's own client, so it resolves kinds as the uninstall did.
				if m, berr := ac.KubeClient.Build(strings.NewReader(rel.Manifest), false); berr == nil {
					manifest = m
				} else {
					obs.unresolved = true
				}
			}
			if err != nil {
				return fmt.Errorf("uninstall failed: %w", err)
			}
			return nil
		})
	var wrapped *helmconfig.Release
	if rel != nil {
		wrapped = toWrapperRelease(rel)
	}
	return obs.result(wrapped, content.Keys{}, manifest), err
}

func (c *client) Rollback(ctx context.Context, releaseName string, cfg *helmconfig.RollbackConfig) (*helmconfig.OperationResult, error) {
	// Rollback re-applies a previous revision's manifest, so it resolves kinds and can hit a stale
	// mapper. A rollback failing on a mapping miss is the worst place for it: it is what someone
	// reaches for when an upgrade has already gone wrong.
	//
	// Its writes are observed like Upgrade's (plumbing#139): a rollback re-applies a manifest, so it
	// creates, patches and deletes children, and a caller recording one audit record per child write
	// must see them.
	obs := writeObserver{release: releaseName, namespace: c.namespace}
	var notServed []string
	err := c.retryOnStaleMapping(ctx, "rollback", c.namespace, c.restConfig, nil,
		func(ac *action.Configuration) error {
			if cfg.LeaveOutUnserved {
				var e error
				if notServed, e = c.leaveOutUnserved(ac, releaseName, cfg.ReleaseVersion); e != nil {
					return fmt.Errorf("rollback failed: %w", e)
				}
			}
			obs.attach(c, ac)
			rollbackClient := action.NewRollback(ac)
			if e := c.applyRollbackConfig(ctx, rollbackClient, cfg); e != nil {
				return e
			}
			if e := rollbackClient.Run(releaseName); e != nil {
				return fmt.Errorf("rollback failed: %w", helm4.WrapApplyError(e))
			}
			return nil
		})
	result := func(rel *helmconfig.Release) *helmconfig.OperationResult {
		r := obs.result(rel, rollbackContentKeysOf(cfg), nil)
		r.NotServed = notServed
		return r
	}
	if err != nil {
		// A failed rollback still returns what it wrote: helm's update continues past per-object
		// errors, so some children may have changed.
		return result(nil), err
	}

	rel, err := c.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		// The rollback's writes happened; only the re-read of the release failed.
		return result(nil), fmt.Errorf("failed to get release after rollback: %w", err)
	}

	return result(rel), nil
}

func (c *client) install(ctx context.Context, namespace, releaseName, chartRef string, cfg *helmconfig.InstallConfig, actionConfig *action.Configuration) (*helmconfig.Release, error) {
	if actionConfig == nil {
		return nil, errors.New("action config is required")
	}

	installClient := action.NewInstall(actionConfig)
	if err := c.applyInstallConfig(ctx, installClient, releaseName, namespace, cfg); err != nil {
		return nil, err
	}
	// action.Upgrade and action.Rollback set this from their own MaxHistory; action.Install has none.
	// The configuration is built per operation, so this reaches no other one.
	actionConfig.Releases.MaxHistory = cfg.MaxHistory
	render := c.ownRender(cfg.PostRenderer, actionConfig.KubeClient, cfg.ActionConfig)

	chart, err := c.loadChart(ctx, chartRef, c.buildGetterOpts(cfg.ActionConfig))
	if err != nil {
		return nil, fmt.Errorf("failed to load chart: %w", err)
	}

	if err := checkChartType(chart); err != nil {
		return nil, fmt.Errorf("chart type check failed: %w", err)
	}

	chart, err = c.checkDependencies(ctx, chart, chartRef, cfg.ActionConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to check dependencies: %w", err)
	}

	// Classify a values-schema violation BEFORE helm flattens it (#325). helm validates again
	// during render and that run is the authority; this one exists only to learn the KIND of
	// failure while chartutil's typed error still exists. Returning early means the caller gets
	// ErrValuesSchema instead of an install failure whose cause is buried in a Status body at a
	// status code that says "not your fault". SkipSchemaValidation skips it with helm's own
	// (plumbing#72).
	if !cfg.SkipSchemaValidation {
		if err := validateValuesSchema(chart, cfg.Values); err != nil {
			return nil, err
		}
	}

	run := func(ctx context.Context) (*release.Release, error) {
		// Here, after retryInstall has put its own parts on actionConfig: the render goes in front of them.
		if err := render.attachTo(actionConfig, chart); err != nil {
			return nil, err
		}
		ri, err := installClient.RunWithContext(ctx, chart, cfg.Values)
		r, rerr := v1Release(ri)
		if rerr != nil {
			return nil, errors.Join(err, rerr)
		}
		if err == nil {
			err = render.finish(r)
		}
		return r, err
	}
	var rel *release.Release
	if cfg.RetryFailed {
		rel, err = c.retryInstall(ctx, installClient, render, run, namespace, cfg, actionConfig)
	} else {
		rel, err = run(ctx)
	}
	if err != nil {
		if nameInUse(err) {
			return nil, fmt.Errorf("install failed: %w: %w", ErrNameInUse, err)
		}
		return nil, fmt.Errorf("install failed: %w", helm4.WrapApplyError(classifyTemplateExecution(err)))
	}

	return toWrapperRelease(rel), nil
}

func (c *client) newActionConfig(ctx context.Context, namespace string, restCfg *rest.Config, actionCfg *helmconfig.ActionConfig) (*action.Configuration, error) {
	actionConfig := action.NewConfiguration(action.ConfigurationSetLogger(c.logHandler))
	driver := os.Getenv("HELM_DRIVER")

	cfgToUse := restCfg
	if cfgToUse == nil {
		cfgToUse = c.restConfig
	}

	if actionCfg != nil && actionCfg.Verbose {
		cfgToUse = rest.CopyConfig(cfgToUse)
		t := tracer.NewTracer(ctx, true)
		if actionCfg.LogWriter != nil {
			t = t.WithWriter(actionCfg.LogWriter)
		}
		cfgToUse.Wrap(func(rt http.RoundTripper) http.RoundTripper {
			return t.WithRoundTripper(rt)
		})
	}

	var clientGetter *RESTClientGetter
	if c.cachedClients != nil {
		clientGetter = NewRESTClientGetterWithCachedClients(namespace, nil, cfgToUse, c.cachedClients)
	} else {
		clientGetter = NewRESTClientGetter(namespace, nil, cfgToUse)
	}
	if err := actionConfig.Init(clientGetter, namespace, driver); err != nil {
		return nil, fmt.Errorf("failed to init action config: %w", err)
	}
	c.h4.EnforceKube(ctx, actionConfig)
	if c.reads != nil {
		if inner, ok := actionConfig.KubeClient.(fullKube); ok {
			c.reads.attach(actionConfig, inner)
		}
	}

	return actionConfig, nil
}

func (c *client) GetRelease(ctx context.Context, releaseName string, cfg *helmconfig.GetConfig) (*helmconfig.Release, error) {
	namespace := c.namespace
	if cfg != nil && cfg.Namespace != "" {
		namespace = cfg.Namespace
	}

	actionConfig, err := c.newActionConfig(ctx, namespace, c.restConfig, nil)
	if err != nil {
		return nil, err
	}

	getClient := action.NewGet(actionConfig)
	applyGetConfig(getClient, cfg)

	rel, err := getClient.Run(releaseName)
	if err != nil {
		if errors.Is(err, driver.ErrReleaseNotFound) {
			return nil, nil // Not found is not an error for GetRelease
		}
		return nil, fmt.Errorf("get release failed: %w", err)
	}
	r, err := v1Release(rel)
	if err != nil || r == nil {
		return nil, err
	}

	return toWrapperRelease(r), nil
}

func (c *client) History(ctx context.Context, releaseName string, cfg *helmconfig.HistoryConfig) ([]*helmconfig.Release, error) {
	namespace := c.namespace
	if cfg != nil && cfg.Namespace != "" {
		namespace = cfg.Namespace
	}

	actionConfig, err := c.newActionConfig(ctx, namespace, c.restConfig, nil)
	if err != nil {
		return nil, err
	}

	// action.History's Max is not set: its Run ignores it and returns every stored revision.
	helmReleases, err := action.NewHistory(actionConfig).Run(releaseName)
	if err != nil {
		if errors.Is(err, driver.ErrReleaseNotFound) {
			return nil, nil // Not found is not an error, as for GetRelease
		}
		return nil, fmt.Errorf("release history failed: %w", err)
	}

	releases := make([]*helmconfig.Release, 0, len(helmReleases))
	for _, rel := range helmReleases {
		r, err := v1Release(rel)
		if err != nil {
			return nil, err
		}
		releases = append(releases, toWrapperRelease(r))
	}
	// The storage driver's query order is not a contract.
	sort.Slice(releases, func(i, j int) bool { return releases[i].Revision < releases[j].Revision })
	return releases, nil
}

func (c *client) ListReleases(ctx context.Context, cfg *helmconfig.ListConfig) ([]*helmconfig.Release, error) {
	actionConfig, err := c.newActionConfig(ctx, c.namespace, c.restConfig, nil)
	if err != nil {
		return nil, err
	}

	listClient := action.NewList(actionConfig)
	applyListConfig(listClient, cfg)

	helmReleases, err := listClient.Run()
	if err != nil {
		return nil, fmt.Errorf("list releases failed: %w", err)
	}

	var releases []*helmconfig.Release
	for _, rel := range helmReleases {
		r, err := v1Release(rel)
		if err != nil {
			return nil, err
		}
		releases = append(releases, toWrapperRelease(r))
	}

	return releases, nil
}

// contentKeysOf is the metadata the caller declared as content for the verdicts (plumbing#124,
// core-provider#465): its authorization annotations and labels.
func contentKeysOf(cfg *helmconfig.UpgradeConfig) content.Keys {
	if cfg == nil {
		return content.Keys{}
	}
	return content.Keys{Annotations: cfg.ContentAnnotations, Labels: cfg.ContentLabels}
}

// rollbackContentKeysOf is RollbackConfig's declared content metadata (core-provider#465); a nil
// config declares nothing.
func rollbackContentKeysOf(cfg *helmconfig.RollbackConfig) content.Keys {
	if cfg == nil {
		return content.Keys{}
	}
	return content.Keys{Annotations: cfg.ContentAnnotations, Labels: cfg.ContentLabels}
}

// ErrNameInUse is an install helm refused because a release of that name is there that it may not
// replace. Nothing was written, and what holds the name is not this call's.
var ErrNameInUse = errors.New("the release name is in use")

// nameInUse matches helm's refusal by its text, the only form helm exposes. Helm 3 words it "re-use".
func nameInUse(err error) bool {
	return strings.Contains(err.Error(), "cannot reuse a name that is still in use")
}

// helmPendingMessage is helm's action.errPending, which helm does not export: the only signal its
// upgrade gives that the latest revision is pending and the call refused to start.
const helmPendingMessage = "another operation (install/upgrade/rollback) is in progress"

// operationInProgress reports whether helm refused an upgrade because another operation holds the
// release: the pending check (errPending, matched by its text, the only form helm exposes) or the
// release-record race, where a concurrent upgrade created the next revision first and storage
// answered ErrReleaseExists. helm calls the two together its pessimistic lock.
func operationInProgress(err error) bool {
	return errors.Is(err, driver.ErrReleaseExists) || strings.Contains(err.Error(), helmPendingMessage)
}
