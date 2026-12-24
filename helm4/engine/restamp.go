package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/kube"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// A custom resource whose managedFields name an older version can refuse every server-side apply.
//
// The API server converts the object to the version of each entry, whoever's it is. For a custom resource that is
// an error in two cases, for good and forced or not:
//
//   - the CRD no longer has that version ("request to convert CR to an invalid group/version");
//   - the object has a field that version doesn't declare ("field not declared in schema").
//
// Every other kind of write keeps working, so Helm 3 never met it. The API server's own kinds are not affected:
// their old versions are known, and a conversion leaves out what the old one doesn't have.
//
// A composition below another one gets there by itself: it is created at one chart version and moved to the next.
// So before such an object is applied its entries come to the version that is written. Between the versions
// of a CRD without a conversion webhook every field has the same name, so everybody keeps exactly what they
// hold. With a webhook the names can differ, so there only the entries that nobody can convert any more, because
// their version is gone, are moved.

// staleVersion reports whether an entry of kind at version has to be moved.
type staleVersion func(kind schema.GroupVersionResource, version string) bool

// kindVersions answers it from the CRDs, each read once per operation, and only for a kind that has an entry at
// another version.
type kindVersions struct {
	c      *client
	crds   map[schema.GroupResource]*apixv1.CustomResourceDefinition
	unread map[schema.GroupResource]error
}

func (c *client) versionsOfKinds() *kindVersions {
	return &kindVersions{c: c, crds: map[schema.GroupResource]*apixv1.CustomResourceDefinition{}, unread: map[schema.GroupResource]error{}}
}

// stale is a staleVersion. A kind without a CRD has no stale entry, and neither has one whose CRD can't be read:
// it may be a built-in kind, where nothing has to move. explain says so if the write then fails.
func (v *kindVersions) stale(kind schema.GroupVersionResource, version string) bool {
	gr := kind.GroupResource()
	crd, known := v.crds[gr]
	if !known {
		var err error
		if crd, err = v.c.readCRD(gr); err != nil {
			crd = nil
			if !apierrors.IsNotFound(err) {
				v.unread[gr] = err
			}
		}
		v.crds[gr] = crd
	}
	if crd == nil {
		return false
	}
	if conv := crd.Spec.Conversion; conv == nil || conv.Strategy != apixv1.WebhookConverter {
		return true
	}
	for _, s := range crd.Spec.Versions {
		if s.Name == version {
			return false
		}
	}
	return true
}

// explain adds to a failed write which CRDs could not be read.
func (v *kindVersions) explain(err error) error {
	if err == nil {
		return nil
	}
	for _, gr := range slices.SortedFunc(maps.Keys(v.unread), func(a, b schema.GroupResource) int { return strings.Compare(a.String(), b.String()) }) {
		err = fmt.Errorf("%w (the managed fields of %s name an older version and were left as they are, because its CRD could not be read: %v)", err, gr, v.unread[gr])
	}
	return err
}

func (c *client) readCRD(gr schema.GroupResource) (*apixv1.CustomResourceDefinition, error) {
	if gr.Group == "" { // no CRD has the core group
		return nil, apierrors.NewNotFound(apixv1.Resource("customresourcedefinitions"), gr.Resource)
	}
	cli, err := apiextclient.NewForConfig(c.restConfig)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), readCRDTimeout)
	defer cancel()
	return cli.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, gr.String(), metav1.GetOptions{})
}

const readCRDTimeout = 30 * time.Second

// moveEntries stores what entries makes of live's managedFields and returns the object as it is afterwards. Its
// controller may write its status in between: then the object is read again and entries asked again.
func (c *client) moveEntries(info *resource.Info, live runtime.Object, entries func(runtime.Object) ([]metav1.ManagedFieldsEntry, error)) (runtime.Object, error) {
	for tries := 1; ; tries++ {
		moved, err := entries(live)
		if err != nil || moved == nil {
			return live, err
		}
		stored, err := c.h4.SetManagedFields(info, live, moved)
		if err == nil {
			return stored, nil
		}
		if !apierrors.IsConflict(err) || tries == moveEntriesTries {
			return live, err
		}
		if live, err = resource.NewHelper(info.Client, info.Mapping).Get(info.Namespace, info.Name); err != nil {
			return nil, fmt.Errorf("reading %s again after a conflict: %w", infoKey(info), err)
		}
	}
}

const moveEntriesTries = 5

// restampAll does it for every live object of target, and brings live up to date. The function it returns
// explains a write that fails afterwards.
func (c *client) restampAll(target kube.ResourceList, live map[string]runtime.Object) (func(error) error, error) {
	versions := c.versionsOfKinds()
	var errs []error
	for _, info := range target {
		key := infoKey(info)
		if live[key] == nil {
			continue
		}
		obj, err := c.moveEntries(info, live[key], func(obj runtime.Object) ([]metav1.ManagedFieldsEntry, error) {
			return restamped(obj, info.Mapping.Resource, versions.stale)
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		live[key] = obj
	}
	return versions.explain, errors.Join(errs...)
}

// applyExisting is helm4's ApplyExisting for an object that may have to be restamped first. stored is the object
// in the release's manifest, nil when it has none.
func (c *client) applyExisting(info *resource.Info, stored, live runtime.Object, versions *kindVersions) error {
	if c.dryRun != nil {
		entries, err := restamped(live, info.Mapping.Resource, versions.stale)
		if err != nil {
			return err
		}
		if entries != nil {
			return c.patchExisting(info, stored)
		}
		return versions.explain(c.h4.ApplyExisting(info))
	}
	if _, err := c.moveEntries(info, live, func(obj runtime.Object) ([]metav1.ManagedFieldsEntry, error) {
		return restamped(obj, info.Mapping.Resource, versions.stale)
	}); err != nil {
		return err
	}
	return versions.explain(c.h4.ApplyExisting(info))
}

// patchExisting asks with a merge patch what an apply would change. A dry run stores no entries, so the apply
// itself would be refused. What the release has and the render doesn't is sent as null. The difference to an
// apply: a field that somebody else owns too would stay.
func (c *client) patchExisting(info *resource.Info, stored runtime.Object) error {
	body, err := json.Marshal(withNulls(contentOf(stored), contentOf(info.Object)))
	if err != nil {
		return err
	}
	obj, err := resource.NewHelper(info.Client, info.Mapping).WithFieldManager(c.h4.FieldManager()).
		Patch(info.Namespace, info.Name, types.MergePatchType, body, nil)
	if err != nil {
		return fmt.Errorf("patching %s: %w", infoKey(info), err)
	}
	return info.Refresh(obj, true)
}

// withNulls is rendered plus a null for every field that stored has and rendered doesn't.
func withNulls(stored, rendered map[string]any) map[string]any {
	out := maps.Clone(rendered)
	for k, was := range stored {
		is, has := rendered[k]
		wasMap, ok1 := was.(map[string]any)
		isMap, ok2 := is.(map[string]any)
		switch {
		case !has:
			out[k] = nil
		case ok1 && ok2:
			out[k] = withNulls(wasMap, isMap)
		}
	}
	return out
}

// restamped is live's managedFields with every stale entry at kind's version; nil when there is none.
func restamped(live runtime.Object, kind schema.GroupVersionResource, stale staleVersion) ([]metav1.ManagedFieldsEntry, error) {
	if live == nil {
		return nil, nil
	}
	acc, err := apimeta.Accessor(live)
	if err != nil {
		return nil, err
	}
	type identity struct{ manager, operation, subresource, apiVersion string }
	at := map[identity]int{}
	var out []metav1.ManagedFieldsEntry
	changed := false
	for _, e := range acc.GetManagedFields() {
		gv, err := schema.ParseGroupVersion(e.APIVersion)
		if err == nil && gv.Group == kind.Group && gv.Version != kind.Version && stale(kind, gv.Version) {
			e.APIVersion, changed = kind.GroupVersion().String(), true
		}
		// One manager can have an entry at each version. They become one: the server would keep only the last.
		id := identity{e.Manager, string(e.Operation), e.Subresource, e.APIVersion}
		i, twice := at[id]
		if !twice {
			at[id] = len(out)
			out = append(out, e)
			continue
		}
		if out[i].FieldsV1, err = unionFieldsV1(out[i].FieldsV1, e.FieldsV1); err != nil {
			return nil, fmt.Errorf("the managed fields of %s %s: %w", acc.GetNamespace(), acc.GetName(), err)
		}
		if out[i].Time == nil || e.Time != nil && out[i].Time.Before(e.Time) {
			out[i].Time = e.Time
		}
	}
	if !changed {
		return nil, nil
	}
	return out, nil
}

func unionFieldsV1(a, b *metav1.FieldsV1) (*metav1.FieldsV1, error) {
	all := &fieldpath.Set{}
	for _, f := range []*metav1.FieldsV1{a, b} {
		if f == nil {
			continue
		}
		s := &fieldpath.Set{}
		if err := s.FromJSON(bytes.NewReader(f.Raw)); err != nil {
			return nil, err
		}
		all = all.Union(s)
	}
	return fieldsV1(all)
}
