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
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	return []kube.WaitOption{
		kube.WithWaitContext(ctx),
		kube.WithKStatusReaders(c.krateoReader()),
	}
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
	return newKrateoStatusReader(func() (meta.RESTMapper, error) {
		httpClient, err := rest.HTTPClientFor(c.rest)
		if err != nil {
			return nil, err
		}
		return apiutil.NewDynamicRESTMapper(c.rest, httpClient)
	}, c.krateoGroups)
}

// ---------------------------------------------------------------------------------------------------
// Krateo CR status reader
// ---------------------------------------------------------------------------------------------------

// krateoStatusReader is an engine.StatusReader (WithKStatusReaders) for Krateo CRs. It judges a CR by
// its own Ready condition and otherwise defers to kstatus (status.Compute), so only the Krateo
// kinds change. It copies the verdict of the composition-dynamic-controller's child rollup,
// krateoEval (core-provider go/composition-dynamic-controller/internal/composition/childhealth.go),
// onto kstatus' vocabulary:
//
//	cdc krateoEval                                      this reader (kstatus)
//	Ready=True (any reason)                             Current (ready)
//	Ready=False TerminalByDesign                        Current: the child declares resting not-Ready as its end state
//	Ready=<not True> with a terminal reason (below)     Failed: Helm's wait stops waiting for it and reports it
//	Ready present, any other reason or status           InProgress (kstatus' own verdict for Ready=False/Unknown)
//	no Ready condition (or no conditions)               kstatus default (Current unless a generic rule says otherwise)
//
// Without this reader kstatus reads Ready=False, whatever the reason, as InProgress
// (cli-utils status.go checkReadyCondition), so a parent's upgrade would sit out the whole timeout on a
// child composition that failed for good.
//
// Not copied: the cdc's "unevaluated" outcomes (Ready=True/AssumedUpToDate, ZeroEvidence, NotObserved,
// ObserveFailed, no conditions). They are a rollup's honest "not assessable"; a wait has no such
// bucket, so True stays Current and the rest stay InProgress / kstatus default as the table says.
//
// Known limit, shared with the cdc: a Ready=True left from before a spec change reads as ready until
// the child's controller rewrites it, so an upgrade can return before a child composition finished
// converging. The reader does not look at observedGeneration of the Ready condition (the cdc does not).
type krateoStatusReader struct {
	mapperFn func() (meta.RESTMapper, error)
	groups   []string

	once   sync.Once
	mapper meta.RESTMapper
	merr   error
}

var _ engine.StatusReader = (*krateoStatusReader)(nil)

func newKrateoStatusReader(mapperFn func() (meta.RESTMapper, error), groups []string) *krateoStatusReader {
	return &krateoStatusReader{mapperFn: mapperFn, groups: groups}
}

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

func (r *krateoStatusReader) ReadStatusForObject(_ context.Context, _ engine.ClusterReader, u *unstructured.Unstructured) (*event.ResourceStatus, error) {
	id := object.UnstructuredToObjMetadata(u)
	res, err := krateoStatus(u)
	if err != nil {
		return &event.ResourceStatus{Identifier: id, Status: status.UnknownStatus, Resource: u, Message: err.Error(), Error: err}, nil
	}
	return &event.ResourceStatus{Identifier: id, Status: res.Status, Resource: u, Message: res.Message}, nil
}

func (r *krateoStatusReader) ReadStatus(ctx context.Context, reader engine.ClusterReader, id object.ObjMetadata) (*event.ResourceStatus, error) {
	r.once.Do(func() { r.mapper, r.merr = r.mapperFn() })
	if r.merr != nil {
		return &event.ResourceStatus{Identifier: id, Status: status.UnknownStatus, Error: r.merr}, nil
	}
	mapping, err := r.mapper.RESTMapping(id.GroupKind)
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

// krateoFailedReasons are the Ready reasons under which the cdc's krateoEval returns childFailed, with
// whether the verdict needs Status=False (the cdc's arm tests the status) or holds under any non-True
// status. Copied from childhealth.go krateoEval at core-provider main c1e32e00; the literals that the cdc
// takes from a package (unstructured-runtime condition.Reason*, plumbing managementpolicy) are spelled
// out here and pinned by TestKrateoFailedReasonsMatchTheCDC against plumbing's constants where plumbing
// has them.
var krateoFailedReasons = map[string]bool{ // reason -> needs Status=False
	// any non-True status
	"Unavailable":                  false,
	"CreateFailed":                 false,
	"UpdateFailed":                 false,
	"AuthorizationDenied":          false,
	"DriftNotConverging":           false,
	"CreateUnreachable":            false,
	"NoCreateVerbDeclared":         false,
	"NoIdentifierRecorded":         false,
	"CreateOutcomeUnknown":         false,
	"CreateOutcomeUnanswerable":    false,
	"CreateOutcomeUnresolved":      false,
	"DeletionWaitsOnCreateOutcome": false,
	// Status=False only
	"SchemaDefaultContradiction":             true,
	"RemoteChartUnreachable":                 true,
	"ValuesSchemaMissing":                    true,
	"DerivedNameTooLong":                     true,
	"TeardownAwaitingDecision":               true,
	"ChartDigestMismatch":                    true,
	"ChartVersionMismatch":                   true,
	"HooksMayNotHaveRun":                     true,
	"InstallFailing":                         true,
	managementpolicy.ReasonCreateWithheld:    true,
	"RecoveryWithheldByPolicy":               true,
	managementpolicy.ReasonCreateNotDeclared: true,
	"CreateRefusedPersistently":              true,
	"SpecChangeNoUpdateVerb":                 true,
	"SpecChangeOutsideCompareScope":          true,
	"DispatchedButNotObserved":               true,
	"CorrelationTokenMissing":                true,
}

// krateoStatus is the pure function the reader runs: it needs no cluster, which is what the tests use.
func krateoStatus(u *unstructured.Unstructured) (*status.Result, error) {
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
		case st == "False" && reason == conditions.ReasonTerminalByDesign:
			return &status.Result{Status: status.CurrentStatus, Message: "Ready=False/TerminalByDesign: resting by declaration"}, nil
		}
		if needsFalse, known := krateoFailedReasons[reason]; known && (!needsFalse || st == "False") {
			return &status.Result{Status: status.FailedStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil
		}
		return &status.Result{Status: status.InProgressStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil
	}
	return status.Compute(u)
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// ---------------------------------------------------------------------------------------------------
// WaitForDelete under hookOnly
// ---------------------------------------------------------------------------------------------------

// deleteWaiter is hookOnly with a REAL WaitForDelete. Helm 4's hookOnly waiter (kube/statuswait.go,
// hookOnlyWaiter) returns nil from Wait, WaitWithJobs AND WaitForDelete, and only WatchUntilReady
// does work. That last no-op is the gap: Helm 4 calls WaitForDelete for (1) a release's resources in
// uninstall (action/uninstall.go:224) and (2) a hook deleted by policy, notably before-hook-creation
// (action/hooks.go:207), so under hookOnly the uninstall returned with children still terminating, and
// a hook Job recreated under the same name raced the old one. Helm 3 waited for both.
//
// This waiter keeps hookOnly's behaviour for everything else and sends WaitForDelete to a status
// watcher built with the same options (context, readers) on first use, so a hookOnly operation that
// never deletes builds nothing extra.
type deleteWaiter struct {
	kube.Waiter
	build func() (kube.Waiter, error)

	once sync.Once
	del  kube.Waiter
	err  error
}

func (w *deleteWaiter) WaitForDelete(resources kube.ResourceList, timeout time.Duration) error {
	w.once.Do(func() { w.del, w.err = w.build() })
	if w.err != nil {
		return fmt.Errorf("helm4: building the delete waiter: %w", w.err)
	}
	return w.del.WaitForDelete(resources, timeout)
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
