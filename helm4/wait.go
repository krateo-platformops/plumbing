package helm4

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/engine"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/event"
	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/fluxcd/cli-utils/pkg/object"
	"github.com/krateo-platformops/plumbing/conditions"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// DefaultOperationTimeout is the 15 minutes the composition-dynamic-controller passes today
// (helmOperationTimeout, core-provider composition.go:73). The library has no default of its own: every
// operation config must carry a positive Timeout (ErrTimeoutRequired), because Helm replaces a zero
// with a 30 s fallback (kube.DefaultStatusWatcherTimeout) that nobody chose and the status watcher
// would then give up on a healthy but slow release.
const DefaultOperationTimeout = 15 * time.Minute

// ErrTimeoutRequired is returned for an operation config whose Timeout is not positive.
var ErrTimeoutRequired = errors.New("helm4: the operation config has no positive Timeout; pass one explicitly (DefaultOperationTimeout is 15m)")

func requireTimeout(d time.Duration) error {
	if d <= 0 {
		return ErrTimeoutRequired
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Wait options
// ---------------------------------------------------------------------------------------------------

// waitOptions are the kube.WaitOptions every action of the Client passes: the operation's context (so
// cancelling it stops the wait, which Helm 4 does not do on its own for the waiters it builds) and the
// Krateo CR status reader. The readers are meaningful for the status-watcher strategy only; under
// hookOnly Helm never evaluates a resource but a hook.
func (c *Client) waitOptions(ctx context.Context) []kube.WaitOption {
	if ctx == nil {
		ctx = context.Background()
	}
	opts := []kube.WaitOption{
		kube.WithWaitContext(ctx),
		kube.WithKStatusReaders(c.krateoReader()),
	}
	if c.readyWait != nil {
		ready, cancel := context.WithCancelCause(ctx)
		context.AfterFunc(c.readyWait, func() { cancel(context.Cause(c.readyWait)) })
		opts = append(opts, kube.WithWaitMethodContext(ready), kube.WithWaitWithJobsMethodContext(ready))
	}
	return opts
}

// WithKrateoGroups names API groups, besides every group ending in krateo.io, whose kinds the status
// watcher judges by their Ready condition like a Krateo CR. The composition-dynamic-controller does the
// same for a kind whose CRD carries krateo.io/owned-by-restdefinition (core-provider#751): a
// RestDefinition's spec.resourceGroup is free-form, so a Krateo kind can live in any group, and the
// group is all the watcher's Supports(GroupKind) sees. A caller that knows those groups passes them.
func WithKrateoGroups(groups ...string) Option {
	return func(c *Client) { c.krateoGroups = append(c.krateoGroups, groups...) }
}

func (c *Client) krateoReader() engine.StatusReader {
	r := newKrateoStatusReader(func() (meta.RESTMapper, error) {
		httpClient, err := rest.HTTPClientFor(c.rest)
		if err != nil {
			return nil, err
		}
		return apiutil.NewDynamicRESTMapper(c.rest, httpClient)
	}, c.krateoGroups)
	r.crdFn = func(ctx context.Context, name string) (*unstructured.Unstructured, error) {
		dc, err := dynamic.NewForConfig(c.rest)
		if err != nil {
			return nil, err
		}
		return dc.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
	}
	return r
}

var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// ---------------------------------------------------------------------------------------------------
// Krateo CR status reader
// ---------------------------------------------------------------------------------------------------

// krateoStatusReader is an engine.StatusReader (WithKStatusReaders) for Krateo CRs. It judges a CR by
// its own Ready condition and otherwise defers to kstatus (status.Compute), so only the Krateo
// kinds change. It copies the verdict of the composition-dynamic-controller's child rollup,
// krateoEval (core-provider go/composition-dynamic-controller/internal/composition/childhealth.go),
// onto kstatus' vocabulary, after two checks the rollup does not need and a wait does:
//
//  1. status.observedGeneration present and < metadata.generation      InProgress ("generation N not yet observed"):
//     whatever Ready says was written for an older spec. Read first, because an upgrade that changes a
//     child's spec leaves the OLD Ready=True in place until the child's controller rewrites it.
//  2. status.observedAnnotationsDigest present and != conditions.JudgedAnnotationsDigest(the live
//     annotations)                                                           InProgress ("judged annotations changed since the verdict"),
//     whatever Ready says, Ready=True, a deliberate or a terminal reason alike. Absent (a writer not yet
//     migrated) falls through unchanged; a present non-string value counts as a mismatch. Read right after
//     rule 1, which wins when both apply. Judged-annotations stamp (2026-12-05).
//  3. no observedGeneration AND no Ready condition, on a kind whose CRD
//     carries the label krateo.io/reports-readiness: "true"                InProgress ("not yet reported"): a new child
//     (the same object on a kind whose CRD does not carry it                its controller has not reconciled yet
//     falls through to kstatus)                                              (Current)
//
// then, as the cdc's krateoEval:
//
//	Ready=True (any reason)                             Current (ready)
//	a deliberate reason (conditions.IsDeliberateReadyReason:
//	  TerminalByDesign/False, ZeroEvidence/Unknown,
//	  ReconcilePaused/Unknown,
//	  ReconcileGracefullyPaused/Unknown)                Current: the child declares resting not-Ready as its end state
//	Ready=<not True> with a terminal reason             Failed: Helm's wait stops waiting for it and reports it
//	                                                    (conditions.IsTerminalReadyReason, the one shared table)
//	Ready present, any other reason or status           InProgress (kstatus' own verdict for Ready=False/Unknown)
//	no Ready condition (and check 2 not applicable)     kstatus default (Current unless a generic rule says otherwise)
//
// A paused object with a pending spec change rests deliberately (core-provider#836): it writes Unknown, not True.
//
// WHAT THE ANNOTATIONS STAMP PROVES (judged-annotations stamp, 2026-12-05). An annotation edit does not bump
// metadata.generation, so observedGeneration cannot tell a verdict from before the edit from one after it, and
// a wait could fail fast on an old terminal verdict a release has just fixed by editing an annotation. The stamp
// proves the verdict was computed with the CURRENT values of the annotations listed in
// conditions.JudgedAnnotations (conditions.IsJudgedAnnotation); an unlisted annotation changes nothing. It does
// not cover cross-object inputs: child health, a CompositionDefinition-level setting, a ClusterRole's grant
// annotations. A kind whose controller is not running never re-stamps, so after a judged-annotation edit the
// wait reads InProgress until its timeout, which is intended.
//
// ZeroEvidence is what composition-dynamic-controller writes when none of a composition's children can be
// assessed, and installer's readiness gate already accepts it as ready, so a Helm wait must not sit out its
// timeout on it.
//
// Paused Deployments never reach this reader: Helm 4 skips them (pkg/kube/statuswait.go:187), so no rule for
// them belongs here.
//
// Without this reader kstatus reads Ready=False, whatever the reason, as InProgress
// (cli-utils status.go checkReadyCondition), so a parent's upgrade would sit out the whole timeout on a
// child composition that failed for good.
//
// THE CRD'S LABEL DECIDES, NEVER THE OBJECT AND NEVER THE CRD'S STATUS SUBRESOURCE, which kinds are waited on
// for a first report: check 2 reads conditions.LabelReportsReadiness on the object's own CRD
// (apiextensions.k8s.io customresourcedefinitions, GET by name, name resolved through the REST mapper; the
// answer, positive or negative, is cached per GroupVersionKind after the first success). The label is the
// kind owner's promise that its controller writes observedGeneration or a Ready on EVERY object. A status
// subresource says nothing of the sort (84 of 263 *.krateo.io CRDs on a test installation declare one and have
// objects with neither field, e.g. every widgets.templates.krateo.io kind), and an object with an empty status
// does not say whether a controller will fill it. Needs get on customresourcedefinitions.apiextensions.k8s.io,
// and only for an object with neither field. If the CRD cannot be read the child is InProgress with the error:
// a wait that cannot tell does not report a child ready.
//
// WHAT THE GENERATION CHECK PROVES, AND WHAT IT DOES NOT. It proves the child's controller SAW the new
// spec and wrote a Ready after it, not that the child's own children converged. For a child composition
// driven by the cdc that holds only as far as the cdc stamps observedGeneration next to a Ready computed
// for THAT generation: its Observe pass can write the new generation beside a Ready derived before the
// Update was applied (core-provider#826). The check is a floor, not a guarantee.
//
// Where observedGeneration is absent but a Ready condition exists the child's freshness is UNKNOWN and the
// Ready is read as it stands (the cdc's own behaviour). Not copied: the cdc's "unevaluated" outcomes
// (Ready=True/AssumedUpToDate, ZeroEvidence, NotObserved, ObserveFailed, no conditions): a wait has no
// such bucket.
type krateoStatusReader struct {
	mapperFn func() (meta.RESTMapper, error)
	crdFn    func(ctx context.Context, name string) (*unstructured.Unstructured, error)
	groups   []string

	once   sync.Once
	mapper meta.RESTMapper
	merr   error

	mu      sync.Mutex
	reports map[schema.GroupVersionKind]bool // carries the readiness label; only successful reads are cached (positive and negative)
}

var _ engine.StatusReader = (*krateoStatusReader)(nil)

func newKrateoStatusReader(mapperFn func() (meta.RESTMapper, error), groups []string) *krateoStatusReader {
	return &krateoStatusReader{mapperFn: mapperFn, groups: groups, reports: map[schema.GroupVersionKind]bool{}}
}

func (r *krateoStatusReader) getMapper() (meta.RESTMapper, error) {
	r.once.Do(func() { r.mapper, r.merr = r.mapperFn() })
	return r.mapper, r.merr
}

// reportsReadiness reads gvk's CRD (never the object) and reports whether it carries the readiness label.
func (r *krateoStatusReader) reportsReadiness(ctx context.Context, gvk schema.GroupVersionKind) (bool, error) {
	r.mu.Lock()
	v, ok := r.reports[gvk]
	r.mu.Unlock()
	if ok {
		return v, nil
	}
	if r.crdFn == nil {
		return false, errors.New("no way to read the CRD")
	}
	m, err := r.getMapper()
	if err != nil {
		return false, err
	}
	mapping, err := m.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return false, fmt.Errorf("mapping %s: %w", gvk, err)
	}
	crd, err := r.crdFn(ctx, mapping.Resource.Resource+"."+gvk.Group)
	if err != nil {
		if apierrors.IsForbidden(err) {
			// Name the grant: without it every install rendering a kind with neither observedGeneration
			// nor Ready reads InProgress until Timeout. Not cached: the next poll asks again.
			return false, &missingRBACError{crd: mapping.Resource.Resource + "." + gvk.Group, kind: gvk.GroupKind().String(), err: err}
		}
		return false, fmt.Errorf("reading the CRD of %s: %w", gvk, err)
	}
	labelled := conditions.ReportsReadiness(crd.GetLabels())
	r.mu.Lock()
	r.reports[gvk] = labelled
	r.mu.Unlock()
	return labelled, nil
}

// missingRBACError is a Forbidden read of a CRD, worded so the operator sees which grant to add.
type missingRBACError struct {
	crd, kind string
	err       error
}

func (e *missingRBACError) Error() string {
	return fmt.Sprintf("missing RBAC: get customresourcedefinitions.apiextensions.k8s.io/%s; required to tell whether %s reports readiness", e.crd, e.kind)
}

func (e *missingRBACError) Unwrap() error { return e.err }

// isKrateoGroup reports whether a group is judged as Krateo: krateo.io, a subdomain of it, or one of extra.
func isKrateoGroup(group string, extra []string) bool {
	if group == "krateo.io" || strings.HasSuffix(group, ".krateo.io") {
		return true
	}
	for _, g := range extra {
		if g == group {
			return true
		}
	}
	return false
}

func (r *krateoStatusReader) Supports(gk schema.GroupKind) bool {
	return isKrateoGroup(gk.Group, r.groups)
}

func (r *krateoStatusReader) ReadStatusForObject(ctx context.Context, _ engine.ClusterReader, u *unstructured.Unstructured) (*event.ResourceStatus, error) {
	id := object.UnstructuredToObjMetadata(u)
	res, err := krateoStatus(u, func() (bool, error) { return r.reportsReadiness(ctx, u.GroupVersionKind()) })
	if err != nil {
		return &event.ResourceStatus{Identifier: id, Status: status.UnknownStatus, Resource: u, Message: err.Error(), Error: err}, nil
	}
	return &event.ResourceStatus{Identifier: id, Status: res.Status, Resource: u, Message: res.Message}, nil
}

func (r *krateoStatusReader) ReadStatus(ctx context.Context, reader engine.ClusterReader, id object.ObjMetadata) (*event.ResourceStatus, error) {
	m, merr := r.getMapper()
	if merr != nil {
		return &event.ResourceStatus{Identifier: id, Status: status.UnknownStatus, Error: merr}, nil
	}
	mapping, err := m.RESTMapping(id.GroupKind)
	if err == nil {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(mapping.GroupVersionKind)
		if err = reader.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Name}, u); err == nil {
			return r.ReadStatusForObject(ctx, reader, u)
		}
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err // the engine's contract: only a context error is returned, not attached
	case apierrors.IsNotFound(err):
		return &event.ResourceStatus{Identifier: id, Status: status.NotFoundStatus, Message: "Resource not found"}, nil
	}
	return &event.ResourceStatus{Identifier: id, Status: status.UnknownStatus, Error: err}, nil
}

// observedGenerationOf returns status.observedGeneration, and whether the object carries one.
func observedGenerationOf(u *unstructured.Unstructured) (int64, bool) {
	v, found, _ := unstructured.NestedFieldNoCopy(u.Object, "status", "observedGeneration")
	if !found {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// observedAnnotationsDigestOf returns status.observedAnnotationsDigest and whether the object carries one:
// present means the key exists as a non-empty string. A present value of another type is reported through
// wrongType (it counts as present and mismatched).
func observedAnnotationsDigestOf(u *unstructured.Unstructured) (value string, present bool, wrongType string) {
	v, found, _ := unstructured.NestedFieldNoCopy(u.Object, "status", conditions.StatusFieldObservedAnnotationsDigest)
	if !found || v == nil {
		return "", false, ""
	}
	s, ok := v.(string)
	if !ok {
		return "", true, fmt.Sprintf("%T", v)
	}
	return s, s != "", ""
}

// krateoStatus is the pure function the reader runs. reportsReadiness says whether the object's CRD
// carries the readiness label; it is called only when the object carries neither observedGeneration nor
// a Ready condition, and what it answers is read from the CRD, never inferred from the object.
func krateoStatus(u *unstructured.Unstructured, reportsReadiness func() (bool, error)) (*status.Result, error) {
	og, hasOG := observedGenerationOf(u)
	if hasOG && og < u.GetGeneration() {
		return &status.Result{Status: status.InProgressStatus, Message: fmt.Sprintf("generation %d not yet observed (observedGeneration %d)", u.GetGeneration(), og)}, nil
	}
	if stamp, hasStamp, badType := observedAnnotationsDigestOf(u); hasStamp {
		if badType != "" {
			return &status.Result{Status: status.InProgressStatus, Message: fmt.Sprintf("status.%s is a %s, not a string", conditions.StatusFieldObservedAnnotationsDigest, badType)}, nil
		}
		if live := conditions.JudgedAnnotationsDigest(u.GetAnnotations()); stamp != live {
			return &status.Result{Status: status.InProgressStatus, Message: fmt.Sprintf("judged annotations changed since the verdict (observedAnnotationsDigest %s, live %s)", stamp, live)}, nil
		}
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]any)
		if !ok || str(cm, "type") != "Ready" {
			continue
		}
		st, reason, msg := str(cm, "status"), str(cm, "reason"), str(cm, "message")
		switch {
		case st == "True":
			return &status.Result{Status: status.CurrentStatus, Message: "Ready=True"}, nil
		case conditions.IsDeliberateReadyReason(st, reason):
			return &status.Result{Status: status.CurrentStatus, Message: fmt.Sprintf("Ready=%s/%s: deliberate resting state (conditions.DeliberateReadyReasons)", st, reason)}, nil
		}
		if conditions.IsTerminalReadyReason(st, reason) {
			return &status.Result{Status: status.FailedStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil
		}
		return &status.Result{Status: status.InProgressStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil
	}
	if !hasOG {
		reports, err := reportsReadiness()
		if err != nil {
			var rbac *missingRBACError
			if errors.As(err, &rbac) {
				return &status.Result{Status: status.InProgressStatus, Message: rbac.Error()}, nil
			}
			return &status.Result{Status: status.InProgressStatus, Message: "cannot tell whether this kind reports readiness: " + err.Error()}, nil
		}
		if reports {
			return &status.Result{Status: status.InProgressStatus, Message: "not yet reported: no observedGeneration and no Ready condition"}, nil
		}
	}
	return status.Compute(u)
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// ---------------------------------------------------------------------------------------------------
// The waits under hookOnly
// ---------------------------------------------------------------------------------------------------

// namedWaiter is hookOnly with a REAL WaitForDelete. Helm 4's hookOnly waiter (kube/statuswait.go,
// hookOnlyWaiter) returns nil from Wait, WaitWithJobs AND WaitForDelete, and only WatchUntilReady
// does work. That last no-op is the gap: Helm 4 calls WaitForDelete for (1) a release's resources in
// uninstall (action/uninstall.go:224) and (2) a hook deleted by policy, notably before-hook-creation
// (action/hooks.go:207), so under hookOnly the uninstall returned with children still terminating, and
// a hook Job recreated under the same name raced the old one. Helm 3 waited for both.
//
// Both ask for their objects by name, as Helm 3 did. Helm 4 lists and watches the object's whole kind in
// the namespace, which a caller whose role names its objects may not do: the first hook whose kind it
// cannot list then fails the operation (core-provider#734). WaitForDelete does not go through Helm's
// status watcher at all: for a Deployment that one reads the ReplicaSets, for a StatefulSet the Pods, and
// it takes an object whose status it cannot read for gone.
//
// Everything else stays hookOnly's: Wait and WaitWithJobs do nothing.
type namedWaiter struct {
	kube.Waiter
	// ctx is the operation's; nil means none.
	ctx context.Context
	// build returns a status watcher that asks only for objects of this name.
	build func(name string) (kube.Waiter, error)
}

func (w *namedWaiter) context(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, timeout)
}

// WatchUntilReady waits for one hook object after the other, all of them within timeout, and returns
// every error. It stops at the first one that it has no time left for.
func (w *namedWaiter) WatchUntilReady(resources kube.ResourceList, timeout time.Duration) error {
	ctx, cancel := w.context(timeout)
	defer cancel()
	end, _ := ctx.Deadline()
	var errs []error
	for _, info := range resources {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, fmt.Errorf("helm4: hook object %s was not waited for: %w", objectName(info), err))...)
		}
		one, err := w.build(info.Name)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("helm4: building the waiter for %q: %w", info.Name, err))...)
		}
		// Never zero: Helm reads that as its own default of 30 s.
		errs = append(errs, one.WatchUntilReady(kube.ResourceList{info}, max(time.Until(end), time.Millisecond)))
	}
	return errors.Join(errs...)
}

// deletePoll is the pause between two looks at the objects that are still there.
var deletePoll = time.Second

// WaitForDelete reads each object by name until the API server says that it is not there. At the end of
// timeout, or when the operation is cancelled, it names every object that is left, in the words of Helm's
// own wait (waitErrorOf reads them). Only NotFound counts as gone. A refused read ends the wait for that
// object with the refusal, because asking again would not change it; any other error is asked again.
func (w *namedWaiter) WaitForDelete(resources kube.ResourceList, timeout time.Duration) error {
	ctx, cancel := w.context(timeout)
	defer cancel()
	type waited struct {
		info        *resource.Info
		status, msg string
	}
	var left []*waited
	for _, info := range resources {
		left = append(left, &waited{info, "Unknown", "not read yet"})
	}
	var refused []error
	for {
		var still []*waited
		for i, o := range left {
			if ctx.Err() != nil {
				still = append(still, left[i:]...)
				break
			}
			obj, err := o.info.Client.Get().NamespaceIfScoped(o.info.Namespace, o.info.Namespaced()).
				Resource(o.info.Mapping.Resource.Resource).Name(o.info.Name).Do(ctx).Get()
			switch {
			case apierrors.IsNotFound(err):
				continue
			case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
				refused = append(refused, fmt.Errorf("helm4: cannot tell whether %s is gone: %w", objectName(o.info), err))
				continue
			case err != nil:
				if o.status == "Unknown" { // else the last answer says more than a failed read
					o.msg = err.Error()
				}
			default:
				o.status, o.msg = "Current", "not marked for deletion"
				if m, merr := meta.Accessor(obj); merr == nil && m.GetDeletionTimestamp() != nil {
					o.status, o.msg = "Terminating", fmt.Sprintf("finalizers: %v", m.GetFinalizers())
				}
			}
			still = append(still, o)
		}
		left = still
		if len(left) == 0 {
			return errors.Join(refused...)
		}
		select {
		case <-ctx.Done():
			errs := refused
			for _, o := range left {
				errs = append(errs, fmt.Errorf("resource %s still exists. status: %s, message: %s", objectName(o.info), o.status, o.msg))
			}
			return errors.Join(append(errs, ctx.Err())...)
		case <-time.After(deletePoll):
		}
	}
}

// objectName is Kind/namespace/name, as Helm's waits write it.
func objectName(info *resource.Info) string {
	kind := ""
	if info.Mapping != nil {
		kind = info.Mapping.GroupVersionKind.Kind
	}
	return kind + "/" + info.Namespace + "/" + info.Name
}

// namedClient is kc for requests about objects of one name.
func namedClient(kc *kube.Client, name string) *kube.Client {
	out := &kube.Client{Factory: namedFactory{Factory: kc.Factory, name: name}, Namespace: kc.Namespace}
	out.SetLogger(kc.Logger().Handler())
	return out
}

type namedFactory struct {
	kube.Factory
	name string
}

func (f namedFactory) DynamicClient() (dynamic.Interface, error) {
	c, err := f.Factory.DynamicClient()
	if err != nil {
		return nil, err
	}
	return namedDynamic{c, f.name}, nil
}

type namedDynamic struct {
	dynamic.Interface
	name string
}

func (d namedDynamic) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	r := d.Interface.Resource(gvr)
	return namedResources{namedResource{r, d.name}, r}
}

type namedResources struct {
	namedResource
	all dynamic.NamespaceableResourceInterface
}

func (r namedResources) Namespace(ns string) dynamic.ResourceInterface {
	return namedResource{r.all.Namespace(ns), r.name}
}

type namedResource struct {
	dynamic.ResourceInterface
	name string
}

func (r namedResource) only(o metav1.ListOptions) metav1.ListOptions {
	o.FieldSelector = fields.OneTermEqualSelector(metav1.ObjectNameField, r.name).String()
	return o
}

func (r namedResource) List(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return r.ResourceInterface.List(ctx, r.only(o))
}

func (r namedResource) Watch(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
	return r.ResourceInterface.Watch(ctx, r.only(o))
}

// ---------------------------------------------------------------------------------------------------
// Typed wait errors
// ---------------------------------------------------------------------------------------------------

// WaitPhase says what was being awaited.
type WaitPhase string

const (
	// WaitPhaseReady: children becoming ready (install, upgrade, rollback under the status watcher).
	WaitPhaseReady WaitPhase = "ready"
	// WaitPhaseDelete: children being deleted (uninstall, hook deletes).
	WaitPhaseDelete WaitPhase = "delete"
)

// ErrWaitTimedOut matches every *WaitError whose wait ran out of time, under errors.Is.
var ErrWaitTimedOut = errors.New("helm4: the wait timed out")

// WaitError is a wait that did not end well: a child that is not ready (still progressing when the
// Timeout ran out, or Failed), or a child that still exists after an uninstall. Resources names them,
// as "Kind/namespace/name", and Err is Helm's own error, still reachable with errors.Is and As.
type WaitError struct {
	Phase WaitPhase
	// TimedOut is true when the Timeout (or the operation's context) ended the wait. False means the
	// wait ended early because every remaining child was in a terminal state (Failed).
	TimedOut  bool
	Resources []string
	Err       error
}

func (e *WaitError) Error() string {
	how := "ended with"
	if e.TimedOut {
		how = "timed out with"
	}
	return fmt.Sprintf("helm4: the %s wait %s %d resource(s) not done: %s: %v", e.Phase, how, len(e.Resources), strings.Join(e.Resources, ", "), e.Err)
}

func (e *WaitError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrWaitTimedOut) true for a wait that timed out.
func (e *WaitError) Is(target error) bool { return target == ErrWaitTimedOut && e.TimedOut }

// The wording of Helm 4's status waiter (kube/statuswait.go: `resource %s/%s/%s not ready. status: %s`
// and `resource %s/%s/%s still exists. status: %s`). There is nothing typed to match, so the text is
// the evidence; the envtests pin it against a real run so a change of wording fails CI.
var (
	notReadyRe = regexp.MustCompile(`resource (\S+) not ready\. status: (\w+)`)
	stillRe    = regexp.MustCompile(`resource (\S+) still exists\. status: (\w+)`)
)

func waitErrorOf(err error) *WaitError {
	if err == nil {
		return nil
	}
	msg := err.Error()
	timedOut := errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, context.DeadlineExceeded.Error())
	collect := func(re *regexp.Regexp) []string {
		var out []string
		for _, m := range re.FindAllStringSubmatch(msg, -1) {
			out = append(out, m[1]+" ("+m[2]+")")
		}
		return out
	}
	if r := collect(notReadyRe); len(r) > 0 {
		return &WaitError{Phase: WaitPhaseReady, TimedOut: timedOut, Resources: r, Err: err}
	}
	if r := collect(stillRe); len(r) > 0 {
		return &WaitError{Phase: WaitPhaseDelete, TimedOut: timedOut, Resources: r, Err: err}
	}
	return nil
}
