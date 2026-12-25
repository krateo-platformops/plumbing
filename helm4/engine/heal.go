package engine

import (
	"errors"
	"reflect"

	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// heal brings the children of a release to the rendered state without a revision and without hooks: it
// creates what is missing, applies what may differ, and deletes what the render dropped. It is what a
// three-way merge was under Helm 3.
//
// WHO DECIDES WHETHER SOMETHING DIFFERS: the API server. A server-side apply that changes nothing is not
// stored, so there is no list of its defaults and normal forms to keep here. There are kinds where it is stored
// all the same: a NetworkPolicy with `egress: []` gets a new generation from every apply and every patch, and
// was written on every pass under Helm 3. appliedObjects is what ends that: once per process.
// certainlyApplied only saves the request where the answer is certain.
//
// As helm's own update does: an error on one object does not stop the others, the result says what was
// done, and nothing is deleted when something could not be applied. An object that was sent is in
// res.Created or res.Updated whatever came back; writeConfirmed tells the two apart.
func (c *client) heal(kc kube.Interface, releaseName, namespace string, current, target kube.ResourceList, live map[string]runtime.Object, absent map[string]bool, unread map[string]error) (*kube.Result, error) {
	// Helm's label and annotations, over whatever the chart says: Helm deletes only what carries them. Before
	// the comparison, so an object that has lost them is not taken for applied.
	stamp := helm4.StampOwnership(releaseName, namespace)
	if err := errors.Join(current.Visit(stamp), target.Visit(stamp)); err != nil {
		return nil, err
	}

	res := &kube.Result{}
	var missing, present kube.ResourceList
	for _, info := range target {
		key := infoKey(info)
		switch {
		case unread[key] != nil:
			// Neither there nor missing. Not sent: see kubeRecorder.Update.
		case absent[key]:
			missing = append(missing, info)
		case certainlyApplied(current.Get(info), info, live[key]) || c.remembered().still(info.Object, live[key]):
			info.Object = live[key]
		default:
			present = append(present, info)
		}
	}

	var errs []error
	if err := unreadError(unread); err != nil {
		errs = append(errs, err)
	}
	if len(missing) > 0 {
		r, err := kc.Update(nil, missing)
		if r != nil {
			res.Created, res.Updated = append(res.Created, r.Created...), append(res.Updated, r.Updated...)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	versions := c.versionsOfKinds()
	for _, info := range present {
		res.Updated = append(res.Updated, info)
		render := info.Object
		var stored runtime.Object
		if before := current.Get(info); before != nil {
			stored = before.Object
		}
		if err := c.applyExisting(info, stored, live[infoKey(info)], versions); err != nil {
			errs = append(errs, err)
			continue
		}
		if c.dryRun == nil { // a dry run applied nothing
			c.remembered().remember(render, info.Object)
		}
	}
	if len(errs) > 0 {
		return res, errors.Join(errs...)
	}
	if dropped := current.Difference(target); len(dropped) > 0 {
		r, err := kc.Update(dropped, nil)
		if r != nil {
			res.Deleted = append(res.Deleted, r.Deleted...)
		}
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func (c *client) remembered() *appliedObjects {
	if c.cachedClients == nil {
		return nil
	}
	return c.cachedClients.applied
}

// certainlyApplied reports that applying target would change nothing:
//
//   - the release's record of the object is the render, so the apply drops no field, and
//   - every field of the render is on the live object with the same value.
//
// The record's trace stamps are of the pass that wrote it, and Reconcile has put the live ones on the render,
// so they are left out of the first comparison and never differ in the second.
//
// Lists have to be equal as a whole: whether the server merges a list by keys or replaces it is not known
// here. A false "no" costs one request that the server answers without storing anything; there is no
// false "yes" that hides drift.
func certainlyApplied(recorded, target *resource.Info, live runtime.Object) bool {
	if recorded == nil || live == nil {
		return false
	}
	r, t, l := contentOf(recorded.Object), contentOf(target.Object), contentOf(live)
	return r != nil && t != nil && l != nil && reflect.DeepEqual(withoutTraceStamps(r), withoutTraceStamps(t)) && covers(l, t)
}
