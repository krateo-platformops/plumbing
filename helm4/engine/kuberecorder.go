package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/content"
	"helm.sh/helm/v4/pkg/action"

	"helm.sh/helm/v4/pkg/kube"
	release "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// fullKube is what helm's actions use on action.Configuration.KubeClient: the interface, and the one
// optional interface they look for with a type assertion (the waiter with options).
type fullKube interface {
	kube.Interface
	kube.InterfaceWaitOptions
}

var _ fullKube = (*kube.Client)(nil)

// kubeOp is the kind of write a kubeWrite recorded.
type kubeOp string

const (
	opCreate kubeOp = "create"
	opUpdate kubeOp = "update"
	opDelete kubeOp = "delete"
)

// kubeWrite is one write helm sent through the KubeClient, as sent and as answered.
type kubeWrite struct {
	op kubeOp
	// hook: every object in the call carries helm.sh/hook, so it is a hook write, not a write to a
	// release child. helm writes hooks in their own calls (hooks.go), never mixed with children.
	hook bool
	// resources is the Create or Delete input; for an Update, original is helm's current list and
	// target the desired one.
	resources, original, target kube.ResourceList
	// live and absent are, for an Update, each target's state just BEFORE the call, keyed by
	// infoKey: the "before" the verdict compares against, as Reconcile's step 4 reads it. live is also set
	// for the Create and the Delete of a hook.
	live   map[string]runtime.Object
	absent map[string]bool
	// unread, of a hook write, are the objects whose state before the call could not be read.
	unread map[string]error
	// owned is, for an Update, the fields helm can write on each target (ownedFieldMasks), taken
	// before the call because the call refreshes target in place.
	owned  map[string]fieldMask
	result *kube.Result
	err    error
	errs   []error
}

// kubeRecorder is the KubeClient plumbing hands helm's actions: it forwards every call to the real
// client and records each write. One recorder per action configuration, so per attempt of
// retryOnStaleMapping, and what it records is only that attempt's writes.
type kubeRecorder struct {
	fullKube
	// awaitChildDeletes: the operation waits until the children it deletes are gone (UninstallConfig.Wait).
	awaitChildDeletes bool
	// takeOver is client.takeOver.
	takeOver func(original, target kube.ResourceList, live map[string]runtime.Object) error
	// restamp is client.restampAll.
	restamp func(target kube.ResourceList, live map[string]runtime.Object) (func(error) error, error)
	mu      sync.Mutex
	writes  []kubeWrite
}

func newKubeRecorder(inner fullKube) *kubeRecorder { return &kubeRecorder{fullKube: inner} }

func (r *kubeRecorder) record(w kubeWrite) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, w)
}

// recorded is a copy of the writes so far.
func (r *kubeRecorder) recorded() []kubeWrite {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]kubeWrite(nil), r.writes...)
}

func (r *kubeRecorder) Create(resources kube.ResourceList, options ...kube.ClientCreateOption) (*kube.Result, error) {
	secretsAsStored(resources)
	w := kubeWrite{op: opCreate, hook: allHooks(resources), resources: resources}
	if w.hook {
		w.live, _, w.unread = readLive(resources) // a server-side apply creates or changes, depending on it
	}
	res, err := r.fullKube.Create(resources, options...)
	w.result, w.err = res, err
	r.record(w)
	return res, err
}

func (r *kubeRecorder) Update(original, target kube.ResourceList, options ...kube.ClientUpdateOption) (*kube.Result, error) {
	secretsAsStored(original)
	secretsAsStored(target)
	// Helm reads each target once more and would go on if that read succeeds. What the chart dropped from an
	// object nobody could read here would then stay for good: the next revision no longer names it.
	live, absent, unread := readLive(target)
	if err := unreadError(unread); err != nil {
		return &kube.Result{}, err // nothing of the release was written
	}
	if r.takeOver != nil {
		if err := r.takeOver(original, target, live); err != nil {
			return &kube.Result{}, err // nothing of the release was written
		}
	}
	explain := func(err error) error { return err }
	if r.restamp != nil {
		var err error
		if explain, err = r.restamp(target, live); err != nil {
			return &kube.Result{}, err // nothing of the release was written
		}
	}
	owned := ownedFieldMasks(original, target)
	res, err := r.fullKube.Update(original, target, options...)
	err = explain(err)
	r.record(kubeWrite{op: opUpdate, hook: allHooks(target), original: original, target: target, live: live, absent: absent, owned: owned, result: res, err: err})
	return res, err
}

// secretsAsStored writes a Secret's stringData as the data the server makes of it. Under a server-side apply the
// server records who owns a stringData key, not the data key it becomes, so a key the chart drops would stay in
// the Secret for good. Every write of an operation goes through here, the creation included: it is what
// decides who owns the keys later.
func secretsAsStored(l kube.ResourceList) {
	for _, info := range l {
		normalizeSecretStringData(info.Object)
	}
}

func (r *kubeRecorder) Delete(resources kube.ResourceList, policy metav1.DeletionPropagation) (*kube.Result, []error) {
	w := kubeWrite{op: opDelete, hook: allHooks(resources), resources: resources}
	if w.hook {
		w.live, _, w.unread = readLive(resources) // helm calls an object that was not there deleted as well
	}
	res, errs := r.fullKube.Delete(resources, policy)
	w.result, w.errs = res, errs
	r.record(w)
	return res, errs
}

// GetWaiterWithOptions hands helm a waiter that waits for a deleted HOOK always (helm creates it again
// under the same name right after) and for deleted children only when the caller asked for it: Helm 4
// awaits an uninstall's children with the same strategy as its hooks.
func (r *kubeRecorder) GetWaiterWithOptions(ws kube.WaitStrategy, opts ...kube.WaitOption) (kube.Waiter, error) {
	w, err := r.fullKube.GetWaiterWithOptions(ws, opts...)
	if err != nil || r.awaitChildDeletes {
		return w, err
	}
	return childDeletes{w}, nil
}

type childDeletes struct{ kube.Waiter }

func (w childDeletes) WaitForDelete(resources kube.ResourceList, timeout time.Duration) error {
	if !allHooks(resources) {
		return nil
	}
	return w.Waiter.WaitForDelete(resources, timeout)
}

// allHooks reports whether every object in l is a hook. An empty list is not a hook write.
func allHooks(l kube.ResourceList) bool {
	if len(l) == 0 {
		return false
	}
	for _, info := range l {
		if annotationOf(info.Object, release.HookAnnotation) == "" {
			return false
		}
	}
	return true
}

// readLive reads each target's live state with a GET that leaves the info untouched, as
// Reconcile's step 4 does. absent are those that are not there: helm's update will create them, and the
// create's own outcome is in the result. unread are those whose read failed otherwise, with the error: whether
// they are there is not known.
func readLive(target kube.ResourceList) (live map[string]runtime.Object, absent map[string]bool, unread map[string]error) {
	live, absent, unread = make(map[string]runtime.Object, len(target)), make(map[string]bool, len(target)), map[string]error{}
	for _, info := range target {
		if info == nil || info.Mapping == nil || info.Client == nil {
			continue
		}
		obj, err := resource.NewHelper(info.Client, info.Mapping).Get(info.Namespace, info.Name)
		switch key := infoKey(info); {
		case err == nil:
			live[key] = obj
		case apierrors.IsNotFound(err):
			absent[key] = true
		default:
			unread[key] = err
		}
	}
	return live, absent, unread
}

// readLiveReporting is readLive for the reads whose `absent` decides a merge strip: an object that could not be
// read counts as absent there, which keeps it as rendered, and logf (slog.Debug when nil) says so. Whoever
// writes it afterwards has to look at unread, or reads it again as kubeRecorder.Update does.
func readLiveReporting(target kube.ResourceList, logf debugLog) (live map[string]runtime.Object, absent map[string]bool, unread map[string]error) {
	live, absent, unread = readLive(target)
	for _, key := range slices.Sorted(maps.Keys(unread)) {
		absent[key] = true
		reportReadFailure(logf, key, unread[key])
	}
	return live, absent, unread
}

// unreadError is one error for all of unread, in a stable order; nil when it is empty.
func unreadError(unread map[string]error) error {
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(unread)) {
		errs = append(errs, fmt.Errorf("reading %s before writing it: %w", key, unread[key]))
	}
	return errors.Join(errs...)
}

// writeObserver collects the writes of every attempt of one operation (retryOnStaleMapping may run
// it twice, and a write an earlier attempt made is still a write) and turns them into the
// operation's OperationResult.
type writeObserver struct {
	recs []*kubeRecorder
	// release and namespace are the release the operation is about.
	release, namespace string
	// unobserved: an attempt's KubeClient could not be wrapped, so its writes are unknown.
	unobserved bool
	// unresolved: an uninstalled release's manifest could not be built, so its kept children
	// cannot be named.
	unresolved bool
}

// attach wraps ac's KubeClient in a recorder for this attempt.
func (o *writeObserver) attach(c *client, ac *action.Configuration) *kubeRecorder {
	inner, ok := ac.KubeClient.(fullKube)
	if !ok {
		o.unobserved = true
		return &kubeRecorder{} // a recorder nobody writes to, so the caller needs no nil check
	}
	r := newKubeRecorder(inner)
	r.takeOver, r.restamp = c.takeOver, c.restampAll
	ac.KubeClient = r
	o.recs = append(o.recs, r)
	return r
}

// result builds the OperationResult. manifest is an uninstalled release's children, for the kept
// verdicts; nil for any other operation.
func (o *writeObserver) result(rel *helmconfig.Release, contentKeys content.Keys, manifest kube.ResourceList) *helmconfig.OperationResult {
	var writes []kubeWrite
	for _, r := range o.recs {
		writes = append(writes, r.recorded()...)
	}
	objs, complete, notAttempted := operationVerdicts(writes, contentKeys, getLive)
	if manifest != nil {
		objs = append(objs, keptByUninstall(manifest, writes, getLive)...)
		sort.SliceStable(objs, func(i, j int) bool { return verdictKey(objs[i]) < verdictKey(objs[j]) })
	}
	var foreign []helmconfig.ForeignObject
	for _, w := range writes {
		if w.op == opUpdate && !w.hook {
			foreign = helmconfig.MergeForeign(foreign, foreignObjects(w.target, w.live, o.release, o.namespace)...)
		}
	}
	return &helmconfig.OperationResult{
		Foreign:             foreign,
		Release:             rel,
		Objects:             objs,
		ObjectsComplete:     complete && !o.unobserved && !o.unresolved,
		ObjectsNotAttempted: notAttempted,
		Hooks:               hookVerdicts(writes),
	}
}
