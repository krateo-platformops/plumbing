package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// versionsOfKinds answers it from the CRDs, each read once, and only for a kind that has an entry at another
// version. A kind without a CRD, and one whose CRD can't be read, has none: the write will tell.
func (c *client) versionsOfKinds() staleVersion {
	read := map[schema.GroupResource]*apixv1.CustomResourceDefinition{}
	return func(kind schema.GroupVersionResource, version string) bool {
		crd, known := read[kind.GroupResource()]
		if !known {
			var err error
			if crd, err = c.readCRD(kind.GroupResource()); err != nil {
				crd = nil
				if !apierrors.IsNotFound(err) {
					c.debugLog("the versions of %s could not be read: %v", kind.GroupResource(), err)
				}
			}
			read[kind.GroupResource()] = crd
		}
		if crd == nil {
			return false
		}
		if conv := crd.Spec.Conversion; conv == nil || conv.Strategy != apixv1.WebhookConverter {
			return true
		}
		for _, v := range crd.Spec.Versions {
			if v.Name == version {
				return false
			}
		}
		return true
	}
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

// restampAll does it for every live object of target, and brings live up to date.
func (c *client) restampAll(target kube.ResourceList, live map[string]runtime.Object) error {
	stale := c.versionsOfKinds()
	var errs []error
	for _, info := range target {
		key := infoKey(info)
		entries, err := restamped(live[key], info.Mapping.Resource, stale)
		if err == nil && entries != nil {
			live[key], err = c.h4.SetManagedFields(info, live[key], entries)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// applyExisting is helm4's ApplyExisting for an object that may have to be restamped first.
func (c *client) applyExisting(info *resource.Info, live runtime.Object, stale staleVersion) error {
	entries, err := restamped(live, info.Mapping.Resource, stale)
	if err != nil {
		return err
	}
	switch {
	case entries == nil:
	case c.dryRun != nil:
		// A dry run stores no entries, so an apply would be refused. A merge patch says the same about the
		// fields of the render.
		body, err := json.Marshal(info.Object)
		if err != nil {
			return err
		}
		obj, err := resource.NewHelper(info.Client, info.Mapping).WithFieldManager(c.h4.FieldManager()).
			Patch(info.Namespace, info.Name, types.MergePatchType, body, nil)
		if err != nil {
			return fmt.Errorf("patching %s: %w", infoKey(info), err)
		}
		return info.Refresh(obj, true)
	default:
		if _, err := c.h4.SetManagedFields(info, live, entries); err != nil {
			return err
		}
	}
	return c.h4.ApplyExisting(info)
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
