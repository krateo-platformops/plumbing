package helm4

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func krateoCR(conds ...map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v1", "kind": "Thing",
		"metadata": map[string]any{"name": "t", "namespace": "ns"},
	}}
	if conds != nil {
		l := make([]any, 0, len(conds))
		for _, c := range conds {
			l = append(l, c)
		}
		u.Object["status"] = map[string]any{"conditions": l}
	}
	return u
}

func ready(st, reason string) map[string]any {
	return map[string]any{"type": "Ready", "status": st, "reason": reason, "message": "m"}
}

func verdict(t *testing.T, u *unstructured.Unstructured) status.Status {
	t.Helper()
	res, err := krateoStatus(u)
	if err != nil {
		t.Fatal(err)
	}
	return res.Status
}

// TestKrateoStatusReadyTrueIsCurrent: Ready=True is ready, whatever the reason (the cdc: `is(childHealthy)`).
func TestKrateoStatusReadyTrueIsCurrent(t *testing.T) {
	for _, reason := range []string{"Available", "AssumedUpToDate", "UpdateNotDeclared", "", "Unavailable"} {
		if got := verdict(t, krateoCR(ready("True", reason))); got != status.CurrentStatus {
			t.Errorf("Ready=True/%s: %s, want Current", reason, got)
		}
	}
}

// TestKrateoStatusTerminalFalseIsFailed: every reason the cdc's krateoEval maps to childFailed is
// Failed here, with the status the cdc's arm needs: a Status=False-only reason is not terminal under
// Unknown, and an any-status reason is.
func TestKrateoStatusTerminalFalseIsFailed(t *testing.T) {
	if len(krateoFailedReasons) != 29 {
		t.Fatalf("%d terminal reasons, want the 29 the cdc maps to childFailed at core-provider c1e32e00: update both together", len(krateoFailedReasons))
	}
	for reason, needsFalse := range krateoFailedReasons {
		if got := verdict(t, krateoCR(ready("False", reason))); got != status.FailedStatus {
			t.Errorf("Ready=False/%s: %s, want Failed", reason, got)
		}
		want := status.FailedStatus
		if needsFalse {
			want = status.InProgressStatus
		}
		if got := verdict(t, krateoCR(ready("Unknown", reason))); got != want {
			t.Errorf("Ready=Unknown/%s: %s, want %s", reason, got, want)
		}
	}
}

// TestKrateoFailedReasonsMatchPlumbing pins the literals that the cdc takes from plumbing packages.
func TestKrateoFailedReasonsMatchPlumbing(t *testing.T) {
	for _, r := range []string{managementpolicy.ReasonCreateWithheld, managementpolicy.ReasonCreateNotDeclared} {
		if _, ok := krateoFailedReasons[r]; !ok {
			t.Errorf("plumbing's %q is not a terminal reason of the reader", r)
		}
	}
	if _, ok := krateoFailedReasons[conditions.ReasonTerminalByDesign]; ok {
		t.Errorf("TerminalByDesign is healthy in the cdc and must not be a failed reason")
	}
}

// TestKrateoStatusTerminalByDesignIsCurrent: a child that declares resting at Ready=False as its end
// state is ready for a wait; waiting on it would run to the Timeout (the cdc: `is(childHealthy)`).
func TestKrateoStatusTerminalByDesignIsCurrent(t *testing.T) {
	if got := verdict(t, krateoCR(ready("False", conditions.ReasonTerminalByDesign))); got != status.CurrentStatus {
		t.Errorf("Ready=False/TerminalByDesign: %s, want Current", got)
	}
}

// TestKrateoStatusInProgress: Ready present and not terminal is in progress, never ready and never failed.
func TestKrateoStatusInProgress(t *testing.T) {
	for _, c := range [][2]string{{"False", "Creating"}, {"False", ""}, {"False", "SomeFutureReason"}, {"Unknown", "Creating"}} {
		if got := verdict(t, krateoCR(ready(c[0], c[1]))); got != status.InProgressStatus {
			t.Errorf("Ready=%s/%s: %s, want InProgress", c[0], c[1], got)
		}
	}
}

// TestKrateoStatusFallsBackToKstatus: no Ready condition is kstatus' default (Current: a leaf CR that
// never carries conditions, the cdc's #72), and a generic rule still applies (a deletion in progress).
func TestKrateoStatusFallsBackToKstatus(t *testing.T) {
	if got := verdict(t, krateoCR()); got != status.CurrentStatus {
		t.Errorf("no conditions: %s, want Current", got)
	}
	if got := verdict(t, krateoCR(map[string]any{"type": "Synced", "status": "False", "reason": "CreateFailed"})); got != status.CurrentStatus {
		t.Errorf("a non-Ready condition only: %s, want Current (only Ready is read)", got)
	}
	u := krateoCR()
	now := metav1.Now()
	u.SetDeletionTimestamp(&now)
	if got := verdict(t, u); got != status.TerminatingStatus {
		t.Errorf("deletionTimestamp set: %s, want Terminating", got)
	}
}

func TestKrateoReaderSupports(t *testing.T) {
	r := newKrateoStatusReader(nil, []string{"things.example.io"})
	for g, want := range map[string]bool{
		"composition.krateo.io": true, "krateo.io": true, "core.krateo.io": true,
		"things.example.io": true, "apps": false, "": false, "example.io": false, "notkrateo.io": false, "krateo.io.evil.com": false,
	} {
		if got := r.Supports(schema.GroupKind{Group: g, Kind: "K"}); got != want {
			t.Errorf("Supports(%q) = %v, want %v", g, got, want)
		}
	}
}

// TestEveryActionCarriesTheKrateoReaderAndAContext: the options of each built action reach the waiter:
// two options (the operation context, the readers), so the guard's "assigns WaitOptions" is not a
// vacuous assignment.
func TestEveryActionCarriesTheKrateoReaderAndAContext(t *testing.T) {
	c := testClient(false)
	cfg := action.NewConfiguration()
	ctx := context.Background()
	in, _ := c.installAction(ctx, cfg, "r", InstallConfig{Namespace: "ns", Wait: WaitStatusWatcher, Timeout: DefaultOperationTimeout})
	up, _ := c.upgradeAction(ctx, cfg, UpgradeConfig{Namespace: "ns", Wait: WaitStatusWatcher, Timeout: DefaultOperationTimeout})
	rb, _ := c.rollbackAction(ctx, cfg, RollbackConfig{Namespace: "ns", Wait: WaitHookOnly, Timeout: DefaultOperationTimeout})
	rc, _ := c.recoverAction(ctx, cfg, 1, RecoverConfig{Namespace: "ns", Wait: WaitHookOnly, Timeout: DefaultOperationTimeout})
	un, _ := c.uninstallAction(ctx, cfg, UninstallConfig{Namespace: "ns", Wait: WaitHookOnly, Timeout: DefaultOperationTimeout})
	for name, got := range map[string]int{"install": len(in.WaitOptions), "upgrade": len(up.WaitOptions), "rollback": len(rb.WaitOptions), "recover": len(rc.WaitOptions), "uninstall": len(un.WaitOptions)} {
		if got != 2 {
			t.Errorf("%s: %d wait options, want 2", name, got)
		}
	}
	if in.WaitStrategy != kube.StatusWatcherStrategy || up.WaitStrategy != kube.StatusWatcherStrategy {
		t.Errorf("install %q upgrade %q, want the status watcher (D4)", in.WaitStrategy, up.WaitStrategy)
	}
	for name, got := range map[string]kube.WaitStrategy{"rollback": rb.WaitStrategy, "recover": rc.WaitStrategy, "uninstall": un.WaitStrategy} {
		if got != kube.HookOnlyStrategy {
			t.Errorf("%s: %q, want hookOnly", name, got)
		}
	}
	if in.Timeout != DefaultOperationTimeout || un.Timeout != DefaultOperationTimeout {
		t.Errorf("the explicit Timeout was not applied: install %s uninstall %s", in.Timeout, un.Timeout)
	}
}

// TestTimeoutIsMandatory: a zero Timeout is refused on every action, not replaced by Helm's 30 s.
func TestTimeoutIsMandatory(t *testing.T) {
	c := testClient(false)
	cfg := action.NewConfiguration()
	ctx := context.Background()
	_, e1 := c.installAction(ctx, cfg, "r", InstallConfig{Namespace: "ns", Wait: WaitStatusWatcher})
	_, e2 := c.upgradeAction(ctx, cfg, UpgradeConfig{Namespace: "ns", Wait: WaitStatusWatcher})
	_, e3 := c.rollbackAction(ctx, cfg, RollbackConfig{Namespace: "ns", Wait: WaitHookOnly})
	_, e4 := c.recoverAction(ctx, cfg, 1, RecoverConfig{Namespace: "ns", Wait: WaitHookOnly})
	_, e5 := c.uninstallAction(ctx, cfg, UninstallConfig{Namespace: "ns", Wait: WaitHookOnly})
	_, e6 := c.uninstallAction(ctx, cfg, UninstallConfig{Namespace: "ns", Timeout: time.Minute})
	for i, e := range []error{e1, e2, e3, e4, e5} {
		if !errors.Is(e, ErrTimeoutRequired) {
			t.Errorf("action %d without a Timeout: %v", i, e)
		}
	}
	if !errors.Is(e6, ErrWaitStrategyRequired) {
		t.Errorf("uninstall without Wait: %v", e6)
	}
}

type fakeWaiter struct {
	hookOnlyNoop
	deletes int
	err     error
}

func (f *fakeWaiter) WaitForDelete(kube.ResourceList, time.Duration) error { f.deletes++; return f.err }

// hookOnlyNoop stands in for Helm's hookOnlyWaiter: it answers every wait with nil.
type hookOnlyNoop struct{}

func (hookOnlyNoop) Wait(kube.ResourceList, time.Duration) error            { return nil }
func (hookOnlyNoop) WaitWithJobs(kube.ResourceList, time.Duration) error    { return nil }
func (hookOnlyNoop) WatchUntilReady(kube.ResourceList, time.Duration) error { return nil }
func (hookOnlyNoop) WaitForDelete(kube.ResourceList, time.Duration) error   { return nil }

// TestHookOnlyWaiterGetsARealWaitForDelete: the enforcing client hands out, for hookOnly, a waiter
// whose WaitForDelete is the status watcher's (built lazily, once) and not Helm's no-op; for the status
// watcher itself it hands out Helm's waiter unchanged.
func TestHookOnlyWaiterGetsARealWaitForDelete(t *testing.T) {
	del := &fakeWaiter{err: errors.New("still there")}
	built := 0
	w := &deleteWaiter{Waiter: hookOnlyNoop{}, build: func() (kube.Waiter, error) { built++; return del, nil }}
	if built != 0 {
		t.Fatal("the delete waiter must be built on first use")
	}
	for i := 0; i < 2; i++ {
		if err := w.WaitForDelete(nil, time.Second); err == nil || err.Error() != "still there" {
			t.Errorf("WaitForDelete = %v, want the status watcher's answer", err)
		}
	}
	if built != 1 || del.deletes != 2 {
		t.Errorf("built %d times, %d deletes: want 1 and 2", built, del.deletes)
	}
	if err := w.Wait(nil, time.Second); err != nil {
		t.Errorf("Wait under hookOnly must stay a no-op: %v", err)
	}
	bad := &deleteWaiter{Waiter: hookOnlyNoop{}, build: func() (kube.Waiter, error) { return nil, errors.New("no mapper") }}
	if err := bad.WaitForDelete(nil, time.Second); err == nil {
		t.Error("a delete waiter that cannot be built must fail the wait, not return nil")
	}
}

// TestWaitErrorOf parses Helm 4's status-waiter wording (pinned against a real run by the envtests).
func TestWaitErrorOf(t *testing.T) {
	timedOut := errors.Join(
		fmt.Errorf("resource Deployment/ns/web not ready. status: InProgress, message: replicas"),
		context.DeadlineExceeded)
	we := waitErrorOf(fmt.Errorf("context deadline exceeded: %w", timedOut))
	if we == nil || we.Phase != WaitPhaseReady || !we.TimedOut || len(we.Resources) != 1 || we.Resources[0] != "Deployment/ns/web (InProgress)" {
		t.Errorf("not-ready timeout: %+v", we)
	}
	if !errors.Is(wrapApplyError(timedOut), ErrWaitTimedOut) {
		t.Error("wrapApplyError must produce a WaitError that is ErrWaitTimedOut")
	}
	failed := waitErrorOf(errors.New("resource Widget/ns/w not ready. status: Failed, message: Ready=False/CreateFailed"))
	if failed == nil || failed.TimedOut || errors.Is(failed, ErrWaitTimedOut) {
		t.Errorf("a failed child is a WaitError that is not a timeout: %+v", failed)
	}
	gone := waitErrorOf(errors.New("resource ConfigMap/ns/held still exists. status: Terminating, message: x\ncontext deadline exceeded"))
	if gone == nil || gone.Phase != WaitPhaseDelete || !gone.TimedOut {
		t.Errorf("delete wait: %+v", gone)
	}
	if waitErrorOf(errors.New("boom")) != nil || waitErrorOf(nil) != nil {
		t.Error("an unrelated error must not become a WaitError")
	}
}
