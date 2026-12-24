package engine

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/yaml"
)

// RollbackConfig.LeaveOutUnserved. Helm's rollback builds every object of the latest revision and of
// the one it rolls back to before it writes, and one kind that is not served fails the build. An
// upgrade that removes a CompositionDefinition removes a CRD, so an upgrade interrupted after that
// could never be rolled back, and every attempt left another pending revision behind.
//
// Hooks are not part of either manifest: a pre-rollback or post-rollback hook of a kind that is not
// served still fails the rollback.

// manifestDoc is one document of a stored manifest. A document without a readable head has no kind
// and is never left out.
type manifestDoc struct {
	text            string
	gvk             schema.GroupVersionKind
	namespace, name string
}

// object is what helm matches release objects by: no version (isMatchingInfo).
func (d manifestDoc) object() string {
	return d.gvk.Group + "/" + d.gvk.Kind + "/" + d.namespace + "/" + d.name
}

func (d manifestDoc) String() string {
	return d.gvk.GroupVersion().String() + "/" + d.gvk.Kind + "/" + d.namespace + "/" + d.name
}

// manifestDocs splits manifest in the order helm wrote it. An object without a namespace is in the
// release's; for a cluster-scoped one that is wrong in the same way in both manifests, so it still
// matches itself.
func manifestDocs(manifest, releaseNamespace string) []manifestDoc {
	split := releaseutil.SplitManifests(manifest)
	keys := make([]string, 0, len(split))
	for k := range split {
		keys = append(keys, k)
	}
	sort.Sort(releaseutil.BySplitManifestsOrder(keys))
	docs := make([]manifestDoc, 0, len(keys))
	for _, k := range keys {
		d := manifestDoc{text: split[k]}
		var head struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(d.text), &head); err == nil && head.Kind != "" && head.APIVersion != "" {
			if gv, err := schema.ParseGroupVersion(head.APIVersion); err == nil {
				d.gvk, d.name, d.namespace = gv.WithKind(head.Kind), head.Metadata.Name, head.Metadata.Namespace
				if d.namespace == "" {
					d.namespace = releaseNamespace
				}
			}
		}
		docs = append(docs, d)
	}
	return docs
}

// unservedDocs returns the documents whose API version the cluster does not serve. mapper only says
// which ones to ask about: it answers "no match" as well when discovery of that one group failed, as
// for an aggregated API whose server is down.
func unservedDocs(docs []manifestDoc, mapper apimeta.RESTMapper, server groupVersionLister) ([]manifestDoc, error) {
	var out []manifestDoc
	asked := map[schema.GroupVersionKind]bool{}
	for _, d := range docs {
		if d.gvk.Empty() {
			continue
		}
		served, known := asked[d.gvk]
		if !known {
			_, err := mapper.RESTMapping(d.gvk.GroupKind(), d.gvk.Version)
			switch {
			case err == nil:
				served = true
			case !apimeta.IsNoMatchError(err):
				return nil, fmt.Errorf("asking whether %s is served: %w", d.gvk, err)
			default:
				if served, err = kindIsServed(server, d.gvk); err != nil {
					return nil, err
				}
				if served {
					return nil, fmt.Errorf("%s is served, but discovery did not list it a moment ago", d.gvk)
				}
			}
			asked[d.gvk] = served
		}
		if !served {
			out = append(out, d)
		}
	}
	return out, nil
}

// groupVersionLister is the part of a discovery client kindIsServed needs. It must not be a cached one:
// a cache answers for a group it does not know with an error of its own, not with the server's 404.
type groupVersionLister interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// kindIsServed asks the API server itself for gvk's group version. Only its 404, or a list without the
// kind, says "not served"; anything else that is not a list says nothing, and is an error.
func kindIsServed(server groupVersionLister, gvk schema.GroupVersionKind) (bool, error) {
	list, err := server.ServerResourcesForGroupVersion(gvk.GroupVersion().String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("asking whether %s is served: %w", gvk, err)
	}
	for _, r := range list.APIResources {
		if r.Kind == gvk.Kind && !strings.Contains(r.Name, "/") {
			return true, nil
		}
	}
	return false, nil
}

// leaveOutUnserved makes ac's rollback of releaseName to revision to (0 is the one before the latest,
// as in helm) leave out what the cluster does not serve, and returns what that is.
func (c *client) leaveOutUnserved(ac *action.Configuration, releaseName string, to int) ([]string, error) {
	last, err := lastRelease(ac.Releases, releaseName)
	if err != nil {
		return nil, fmt.Errorf("reading the latest revision: %w", err)
	}
	if to == 0 {
		to = last.Version - 1
	}
	r, err := ac.Releases.Get(releaseName, to)
	if err != nil {
		return nil, fmt.Errorf("reading revision %d: %w", to, err)
	}
	target, err := v1Release(r)
	if err != nil {
		return nil, fmt.Errorf("reading revision %d: %w", to, err)
	}
	if c.cachedClients != nil {
		// Only fresh discovery can say what is served: a stale mapper would leave out an object the
		// rollback has to restore, or write one whose CRD is gone.
		c.cachedClients.mapper.Reset()
	}
	mapper, err := ac.RESTClientGetter.ToRESTMapper()
	if err != nil {
		return nil, fmt.Errorf("rest mapper: %w", err)
	}
	server, err := discovery.NewDiscoveryClientForConfig(c.restConfig)
	if err != nil {
		return nil, fmt.Errorf("discovery client: %w", err)
	}
	manifests := map[string][]manifestDoc{}
	var all []manifestDoc
	for _, m := range []string{last.Manifest, target.Manifest} {
		if _, seen := manifests[m]; !seen {
			manifests[m] = manifestDocs(m, last.Namespace)
			all = append(all, manifests[m]...)
		}
	}
	unserved, err := unservedDocs(all, mapper, server)
	if err != nil {
		return nil, err
	}
	if len(unserved) == 0 {
		return nil, nil
	}
	inner, ok := ac.KubeClient.(fullKube)
	if !ok {
		return nil, errors.New("the kube client cannot leave objects out")
	}

	// By object, not by document: a rollback deletes what the latest revision names and the target does
	// not, so an object taken out of the target alone would be deleted at the version that is served.
	out, names := map[string]bool{}, map[string]bool{}
	for _, d := range unserved {
		out[d.object()], names[d.String()] = true, true
	}
	k := &leaveOutKube{fullKube: inner, manifests: map[string]string{}}
	for m, docs := range manifests {
		kept := make([]string, 0, len(docs))
		for _, d := range docs {
			if d.gvk.Empty() || !out[d.object()] {
				kept = append(kept, d.text)
			}
		}
		k.manifests[m] = strings.Join(kept, "\n---\n")
	}
	ac.KubeClient = k
	list := make([]string, 0, len(names))
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	return list, nil
}

// leaveOutKube builds the two manifests of a rollback without the objects that are left out. Anything
// else it is asked to build, a hook for one, is built as it is.
type leaveOutKube struct {
	fullKube
	manifests map[string]string // a stored manifest: what is built for it
}

func (k *leaveOutKube) Build(r io.Reader, validate bool) (kube.ResourceList, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	m := string(b)
	if kept, ok := k.manifests[m]; ok {
		m = kept
	}
	return k.fullKube.Build(strings.NewReader(m), validate)
}

// filterUnservedDocs returns manifest without the documents whose API version the cluster does not
// serve, and what those are ("group/version, Kind=..."). mapper only says which ones to ask server
// about (see kindIsServed): an object is not forgotten because the discovery of its group failed for a
// moment. behind is true when the server serves something mapper does not know. A document without a
// readable head is kept.
func filterUnservedDocs(manifest string, mapper apimeta.RESTMapper, server groupVersionLister) (kept string, dropped []string, behind bool, err error) {
	var texts []string
	for _, d := range manifestDocs(manifest, "") {
		if strings.TrimSpace(d.text) == "" {
			continue
		}
		if !d.gvk.Empty() {
			_, merr := mapper.RESTMapping(d.gvk.GroupKind(), d.gvk.Version)
			if merr != nil && !apimeta.IsNoMatchError(merr) {
				return "", nil, false, fmt.Errorf("asking whether %s is served: %w", d.gvk, merr)
			}
			if merr != nil {
				served, serr := kindIsServed(server, d.gvk)
				if serr != nil {
					return "", nil, false, serr
				}
				if !served {
					dropped = append(dropped, d.gvk.String())
					continue
				}
				behind = true
			}
		}
		texts = append(texts, d.text)
	}
	if len(dropped) == 0 {
		return manifest, nil, behind, nil
	}
	return strings.Join(texts, "\n---\n"), dropped, behind, nil
}

// servedManifest is filterUnservedDocs with ac's mapper and the API server. A shared mapper that turns
// out to be behind is reset, so that the kinds it did not know can be built.
func (c *client) servedManifest(ac *action.Configuration, manifest string) (string, []string, error) {
	mapper, err := ac.RESTClientGetter.ToRESTMapper()
	if err != nil {
		return "", nil, fmt.Errorf("rest mapper: %w", err)
	}
	server, err := discovery.NewDiscoveryClientForConfig(c.restConfig)
	if err != nil {
		return "", nil, fmt.Errorf("discovery client: %w", err)
	}
	kept, dropped, behind, err := filterUnservedDocs(manifest, mapper, server)
	if behind && c.cachedClients != nil {
		c.cachedClients.mapper.Reset()
	}
	return kept, dropped, err
}
