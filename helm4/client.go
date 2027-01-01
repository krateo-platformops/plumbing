package helm4

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/client-go/rest"
)

// Client runs Helm 4 operations with the guarantees the package documents. Build it with NewClient.
// It is safe for concurrent use: every operation builds its own action.Configuration.
type Client struct {
	rest           *rest.Config
	fieldManager   string
	forceConflicts bool
	validation     FieldValidation
	discoveryCache bool
	krateoGroups   []string
	cache          *discoveryCache
	driver         string
	readyWait      context.Context // WithReadyWaitContext

	logger atomic.Pointer[slog.Handler]
}

// The field manager lives in a package variable of Helm (kube.ManagedFieldsManager) that every apply
// reads, so this process can use ONE name. claimFieldManager sets it, and refuses a second, different
// name rather than let two Clients race on it. Releasing it is not offered: a manager that changed
// under a running operation would split one release's ownership between two names.
var (
	fieldManagerMu sync.Mutex
	claimedManager string
)

func claimFieldManager(name string) error {
	fieldManagerMu.Lock()
	defer fieldManagerMu.Unlock()
	if claimedManager != "" && claimedManager != name {
		return fmt.Errorf("%w: %q (this Client asked for %q)", ErrFieldManagerConflict, claimedManager, name)
	}
	if claimedManager == "" && kube.ManagedFieldsManager != "" && kube.ManagedFieldsManager != name {
		return fmt.Errorf("%w: kube.ManagedFieldsManager is already %q (this Client asked for %q)",
			ErrFieldManagerConflict, kube.ManagedFieldsManager, name)
	}
	claimedManager = name
	kube.ManagedFieldsManager = name
	return nil
}

// NewClient returns a Client for the cluster cfg points at. WithFieldManager is required.
// The storage driver is Helm's HELM_DRIVER (secrets by default), as plumbing/helm/v3 reads it.
func NewClient(cfg *rest.Config, opts ...Option) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("helm4: a rest.Config is required")
	}
	c := &Client{rest: rest.CopyConfig(cfg), driver: os.Getenv("HELM_DRIVER")}
	for _, o := range opts {
		o(c)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	if c.discoveryCache {
		c.cache = &discoveryCache{}
	}
	if err := claimFieldManager(c.fieldManager); err != nil {
		return nil, err
	}
	return c, nil
}

// SetLogger sends Helm's logging (action, storage driver and kube client, all log/slog in Helm 4)
// to h, for the operations that start after the call. nil restores slog.Default's handler.
func (c *Client) SetLogger(h slog.Handler) {
	if h == nil {
		c.logger.Store(nil)
		return
	}
	c.logger.Store(&h)
}

func (c *Client) handler() slog.Handler {
	if h := c.logger.Load(); h != nil {
		return *h
	}
	return slog.Default().Handler()
}

// ResetDiscoveryCache drops what WithDiscoveryCache cached. It does nothing without that option.
func (c *Client) ResetDiscoveryCache() {
	if c.cache != nil {
		c.cache.reset()
	}
}

// FieldManager returns the server-side apply manager every write of this Client carries.
func (c *Client) FieldManager() string { return c.fieldManager }

// newConfig builds the action configuration of one operation in namespace ns, on the enforcing kube
// client. The returned *enforcingKube is the one installed on it.
func (c *Client) newConfig(ctx context.Context, ns string) (*action.Configuration, *enforcingKube, error) {
	if ns == "" {
		return nil, nil, errors.New("helm4: a namespace is required")
	}
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(c.handler()))
	getter := &restClientGetter{namespace: ns, rest: c.rest, cache: c.cache}
	if err := cfg.Init(getter, ns, c.driver); err != nil {
		return nil, nil, fmt.Errorf("helm4: initialising the action configuration: %w", err)
	}
	ek := &enforcingKube{
		ctx:        ctx,
		Interface:  cfg.KubeClient,
		force:      c.forceConflicts,
		validation: kube.FieldValidationDirective(c.validation),
	}
	cfg.KubeClient = ek
	return cfg, ek, nil
}
