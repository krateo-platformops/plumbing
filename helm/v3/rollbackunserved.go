package helm

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	"helm.sh/helm/v3/pkg/releaseutil"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// RollbackConfig.LeaveOutUnserved. Helm's rollback builds every object of the latest revision and of
// the one it rolls back to before it writes, and one kind that is not served fails the build. An
// upgrade that removes a CompositionDefinition removes a CRD, so an upgrade interrupted after that
// could never be rolled back, and every attempt left another pending revision behind.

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

// unservedDocs returns the documents whose API version mapper does not know. Any other answer of the
// mapper is an error: an object is not left out because discovery could not be read.
func unservedDocs(docs []manifestDoc, mapper apimeta.RESTMapper) ([]manifestDoc, error) {
	var out []manifestDoc
	for _, d := range docs {
		if d.gvk.Empty() {
			continue
		}
		_, err := mapper.RESTMapping(d.gvk.GroupKind(), d.gvk.Version)
		switch {
		case err == nil:
		case apimeta.IsNoMatchError(err):
			out = append(out, d)
		default:
			return nil, fmt.Errorf("asking whether %s is served: %w", d.gvk, err)
		}
	}
	return out, nil
}

// leaveOutUnserved makes ac's rollback of releaseName to revision to (0 is the one before the latest,
// as in helm) leave out what the cluster does not serve, and returns what that is.
func (c *client) leaveOutUnserved(ac *action.Configuration, releaseName string, to int) ([]string, error) {
	last, err := ac.Releases.Last(releaseName)
	if err != nil {
		return nil, fmt.Errorf("reading the latest revision: %w", err)
	}
	if to == 0 {
		to = last.Version - 1
	}
	target, err := ac.Releases.Get(releaseName, to)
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
	manifests := map[string][]manifestDoc{}
	var all []manifestDoc
	for _, m := range []string{last.Manifest, target.Manifest} {
		if _, seen := manifests[m]; !seen {
			manifests[m] = manifestDocs(m, last.Namespace)
			all = append(all, manifests[m]...)
		}
	}
	unserved, err := unservedDocs(all, mapper)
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
