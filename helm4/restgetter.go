package helm4

import (
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// discoveryCache is the discovery client and mapper WithDiscoveryCache shares between operations.
type discoveryCache struct {
	mu        sync.Mutex
	discovery discovery.CachedDiscoveryInterface
	mapper    *restmapper.DeferredDiscoveryRESTMapper
}

func (d *discoveryCache) get(cfg *rest.Config) (discovery.CachedDiscoveryInterface, *restmapper.DeferredDiscoveryRESTMapper, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.discovery == nil {
		dc, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			return nil, nil, err
		}
		d.discovery = memory.NewMemCacheClient(dc)
		d.mapper = restmapper.NewDeferredDiscoveryRESTMapper(d.discovery)
	}
	return d.discovery, d.mapper, nil
}

func (d *discoveryCache) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.discovery != nil {
		d.discovery.Invalidate()
	}
}

// restClientGetter is the genericclioptions.RESTClientGetter Helm needs, built from a rest.Config
// (there is no kubeconfig file). With a non-nil cache it reuses one discovery client and mapper;
// without one each call builds a new, uncached pair, which is Helm's own behaviour.
type restClientGetter struct {
	namespace string
	rest      *rest.Config
	cache     *discoveryCache
}

var _ genericclioptions.RESTClientGetter = (*restClientGetter)(nil)

func (g *restClientGetter) ToRESTConfig() (*rest.Config, error) { return rest.CopyConfig(g.rest), nil }

func (g *restClientGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	cfg, _ := g.ToRESTConfig()
	if g.cache != nil {
		dc, _, err := g.cache.get(cfg)
		return dc, err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return memory.NewMemCacheClient(dc), nil
}

func (g *restClientGetter) ToRESTMapper() (meta.RESTMapper, error) {
	dc, err := g.ToDiscoveryClient()
	if err != nil {
		return nil, err
	}
	var mapper meta.RESTMapper
	if g.cache != nil {
		cfg, _ := g.ToRESTConfig()
		_, m, err := g.cache.get(cfg)
		if err != nil {
			return nil, err
		}
		mapper = m
	} else {
		mapper = restmapper.NewDeferredDiscoveryRESTMapper(dc)
	}
	return restmapper.NewShortcutExpander(mapper, dc, nil), nil
}

// ToRawKubeConfigLoader answers only the namespace question Helm's factory asks of it: there is no
// kubeconfig, the rest.Config is the whole connection.
func (g *restClientGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	overrides := &clientcmd.ConfigOverrides{ClusterDefaults: clientcmd.ClusterDefaults}
	overrides.Context.Namespace = g.namespace
	return clientcmd.NewDefaultClientConfig(*clientcmdapi.NewConfig(), overrides)
}
