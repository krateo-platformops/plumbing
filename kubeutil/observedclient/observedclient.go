// Package observedclient wraps a dynamic client so that every write to chosen resources is reported, with the object
// before and after it. A controller whose writes are spread over many functions records them all in one place.
package observedclient

import (
	"context"
	"slices"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// Write is one request that was sent and could have changed an object. A dry run and a write to a subresource are not
// reported.
//
// With an Err, Before is what the request was bound to and not what is stored now (a 409), and after a timeout the
// write may have happened all the same. An accepted delete may only have set the deletionTimestamp of an object that
// has finalizers.
type Write struct {
	Resource        schema.GroupVersionResource
	Namespace, Name string
	// Verb is the request's: create, update, patch, apply, delete or deletecollection (which has no Name).
	Verb string
	// Before is the object the write replaced or deleted. Nil when it isn't known: Before is what this client read
	// last, and only if the request itself was bound to that version (the resourceVersion of an update, the
	// precondition of a delete). Always nil for a create, and for a patch.
	Before *unstructured.Unstructured
	// After is what the API server returned; nil on an error and for a delete.
	After *unstructured.Unstructured
	// Unchanged: the API server accepted the write and stored nothing (the resourceVersion is Before's). False also
	// when that is not known: for a patch, an apply, and an update without Before.
	Unchanged bool
	Err       error
}

// New returns a client that behaves as dyn and calls observe after every write to one of resources, in the caller's
// goroutine. Every other resource is dyn's own: nothing of it is held or reported.
//
// It holds a copy of each object of resources that it reads, so make one for a pass and not for the life of the
// process. observe must neither change the objects it gets nor keep them after it returns: Before is the client's own
// copy, and After is the object the caller gets and may change. To hand them on, copy them first.
func New(dyn dynamic.Interface, observe func(context.Context, Write), resource schema.GroupVersionResource, more ...schema.GroupVersionResource) dynamic.Interface {
	return &client{Interface: dyn, observe: observe, resources: append([]schema.GroupVersionResource{resource}, more...),
		read: map[key]*unstructured.Unstructured{}}
}

type key struct {
	gvr             schema.GroupVersionResource
	namespace, name string
}

type client struct {
	dynamic.Interface
	observe   func(context.Context, Write)
	resources []schema.GroupVersionResource
	mu        sync.Mutex
	read      map[key]*unstructured.Unstructured
}

func (c *client) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	n := c.Interface.Resource(gvr)
	if !slices.Contains(c.resources, gvr) {
		return n
	}
	return &namespaceable{resource: resource{ResourceInterface: n, c: c, gvr: gvr}, all: n}
}

func (c *client) keep(k key, u *unstructured.Unstructured) {
	if u == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.read[k] = u.DeepCopy() // the caller may change what it got
}

func (c *client) forget(k key) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.read, k)
}

// at returns the object last seen at k if it is the version rv.
func (c *client) at(k key, rv string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u := c.read[k]; u != nil && rv != "" && u.GetResourceVersion() == rv {
		return u
	}
	return nil
}

type namespaceable struct {
	resource
	all dynamic.NamespaceableResourceInterface
}

func (n *namespaceable) Namespace(ns string) dynamic.ResourceInterface {
	return &resource{ResourceInterface: n.all.Namespace(ns), c: n.c, gvr: n.gvr, namespace: ns}
}

type resource struct {
	dynamic.ResourceInterface
	c         *client
	gvr       schema.GroupVersionResource
	namespace string
}

func (r *resource) key(name string) key { return key{r.gvr, r.namespace, name} }

func (r *resource) Get(ctx context.Context, name string, o metav1.GetOptions, sub ...string) (*unstructured.Unstructured, error) {
	u, err := r.ResourceInterface.Get(ctx, name, o, sub...)
	if err == nil && len(sub) == 0 {
		r.c.keep(r.key(name), u)
	}
	return u, err
}

func (r *resource) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	l, err := r.ResourceInterface.List(ctx, o)
	if err == nil && l != nil {
		for i := range l.Items {
			u := &l.Items[i]
			r.c.keep(key{r.gvr, u.GetNamespace(), u.GetName()}, u)
		}
	}
	return l, err
}

// wrote reports a write that returns the object, and keeps the object for the next one.
func (r *resource) wrote(ctx context.Context, verb, name string, before, after *unstructured.Unstructured, err error, dry, sub []string) {
	if len(dry) > 0 || len(sub) > 0 {
		return
	}
	w := Write{Resource: r.gvr, Namespace: r.namespace, Name: name, Verb: verb, Before: before, Err: err}
	if err == nil {
		w.After = after
		w.Unchanged = before != nil && after != nil && before.GetResourceVersion() == after.GetResourceVersion()
		r.c.keep(r.key(name), after)
	}
	r.c.observe(ctx, w)
}

func (r *resource) Create(ctx context.Context, obj *unstructured.Unstructured, o metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	u, err := r.ResourceInterface.Create(ctx, obj, o, sub...)
	name := obj.GetName()
	if u != nil && err == nil { // generateName
		name = u.GetName()
	}
	r.wrote(ctx, "create", name, nil, u, err, o.DryRun, sub)
	return u, err
}

func (r *resource) Update(ctx context.Context, obj *unstructured.Unstructured, o metav1.UpdateOptions, sub ...string) (*unstructured.Unstructured, error) {
	before := r.c.at(r.key(obj.GetName()), obj.GetResourceVersion())
	u, err := r.ResourceInterface.Update(ctx, obj, o, sub...)
	r.wrote(ctx, "update", obj.GetName(), before, u, err, o.DryRun, sub)
	return u, err
}

func (r *resource) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, o metav1.PatchOptions, sub ...string) (*unstructured.Unstructured, error) {
	u, err := r.ResourceInterface.Patch(ctx, name, pt, data, o, sub...)
	r.wrote(ctx, "patch", name, nil, u, err, o.DryRun, sub)
	return u, err
}

func (r *resource) Apply(ctx context.Context, name string, obj *unstructured.Unstructured, o metav1.ApplyOptions, sub ...string) (*unstructured.Unstructured, error) {
	u, err := r.ResourceInterface.Apply(ctx, name, obj, o, sub...)
	r.wrote(ctx, "apply", name, nil, u, err, o.DryRun, sub)
	return u, err
}

func (r *resource) Delete(ctx context.Context, name string, o metav1.DeleteOptions, sub ...string) error {
	var before *unstructured.Unstructured
	if p := o.Preconditions; p != nil && p.ResourceVersion != nil {
		before = r.c.at(r.key(name), *p.ResourceVersion)
	}
	err := r.ResourceInterface.Delete(ctx, name, o, sub...)
	if len(o.DryRun) == 0 && len(sub) == 0 {
		if err == nil {
			r.c.forget(r.key(name))
		}
		r.c.observe(ctx, Write{Resource: r.gvr, Namespace: r.namespace, Name: name, Verb: "delete", Before: before, Err: err})
	}
	return err
}

func (r *resource) DeleteCollection(ctx context.Context, o metav1.DeleteOptions, l metav1.ListOptions) error {
	err := r.ResourceInterface.DeleteCollection(ctx, o, l)
	if len(o.DryRun) == 0 {
		r.c.observe(ctx, Write{Resource: r.gvr, Namespace: r.namespace, Verb: "deletecollection", Err: err})
	}
	return err
}
