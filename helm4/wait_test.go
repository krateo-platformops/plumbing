package helm4

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/krateo-platformops/plumbing/conditions"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"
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
	res, err := krateoStatus(u, func() (bool, error) { return false, nil })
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

// TestKrateoStatusTerminalFalseIsFailed: every reason in plumbing's shared table is Failed here, with the
// status the table says it needs: a Ready=False-only reason is not terminal under Unknown, an any-status
// one is.
func TestKrateoStatusTerminalFalseIsFailed(t *testing.T) {
	table := conditions.TerminalReadyReasons()
	if len(table) == 0 {
		t.Fatal("the shared table is empty: the loop below would test nothing")
	}
	for _, r := range table {
		if got := verdict(t, krateoCR(ready("False", r.Reason))); got != status.FailedStatus {
			t.Errorf("Ready=False/%s: %s, want Failed", r.Reason, got)
		}
		want := status.FailedStatus
		if r.NeedsFalse {
			want = status.InProgressStatus
		}
		if got := verdict(t, krateoCR(ready("Unknown", r.Reason))); got != want {
			t.Errorf("Ready=Unknown/%s: %s, want %s", r.Reason, got, want)
		}
	}
}

// TestNoLocalCopyOfTheTerminalReasons is a source guard: helm4 reads plumbing's conditions table and holds
// no table of its own, so the cdc rollup and the wait cannot disagree on whether a child failed. It fails
// if a map or slice literal keyed or listing three or more of the table's reasons appears in non-test code.
func TestNoLocalCopyOfTheTerminalReasons(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{}
	for _, r := range conditions.TerminalReadyReasons() {
		reasons[r.Reason] = true
	}
	files := 0
	for _, pkg := range pkgs {
		for fname, f := range pkg.Files {
			if strings.HasSuffix(fname, "_test.go") {
				continue
			}
			files++
			if n := reasonLiterals(f, reasons); n >= 3 {
				t.Errorf("%s holds %d of the terminal reasons as string literals: read conditions.IsTerminalReadyReason instead of copying the table", fname, n)
			}
		}
	}
	if files == 0 {
		t.Fatal("the guard looked at no files")
	}
	// Control: the guard flags a file that carries a copy.
	f, err := parser.ParseFile(token.NewFileSet(), "copy.go", `package p
var m = map[string]bool{"CreateFailed": false, "UpdateFailed": false, "InstallFailing": true}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := reasonLiterals(f, reasons); n != 3 {
		t.Fatalf("control: found %d reasons in a file that copies 3, want 3", n)
	}
}

func reasonLiterals(f *ast.File, reasons map[string]bool) int {
	n := 0
	ast.Inspect(f, func(x ast.Node) bool {
		if bl, ok := x.(*ast.BasicLit); ok && bl.Kind == token.STRING {
			if s, err := strconv.Unquote(bl.Value); err == nil && reasons[s] {
				n++
			}
		}
		return true
	})
	return n
}

// TestKrateoStatusTerminalByDesignIsCurrent: a child that declares resting at Ready=False as its end
// state is ready for a wait; waiting on it would run to the Timeout (the cdc: `is(childHealthy)`).
func TestKrateoStatusTerminalByDesignIsCurrent(t *testing.T) {
	if got := verdict(t, krateoCR(ready("False", conditions.ReasonTerminalByDesign))); got != status.CurrentStatus {
		t.Errorf("Ready=False/TerminalByDesign: %s, want Current", got)
	}
}

// TestKrateoStatusDeliberateReasons: the deliberate table (conditions.DeliberateReadyReasons) is Current only at
// its own status; the same reason at another status is not deliberate. CreateOutcomeUnknown left the terminal
// table in conditions v1.126.0 (it was Failed before; it is bounded upstream), so it is InProgress now.
func TestKrateoStatusDeliberateReasons(t *testing.T) {
	cases := []struct {
		st, reason string
		want       status.Status
	}{
		{"Unknown", conditions.ReasonZeroEvidence, status.CurrentStatus},
		{"False", conditions.ReasonZeroEvidence, status.InProgressStatus},
		{"False", conditions.ReasonTerminalByDesign, status.CurrentStatus},
		{"Unknown", conditions.ReasonTerminalByDesign, status.InProgressStatus},
		{"False", "CreateOutcomeUnknown", status.InProgressStatus},
		{"False", "CreateFailed", status.FailedStatus},
		{"False", conditions.ReasonBlockedUntilSpecChange, status.FailedStatus},
		// a paused object with a pending spec change writes Unknown (core-provider#836): deliberate. False is not.
		// True is Current through the Ready=True rule, not the deliberate table.
		{"Unknown", conditions.ReasonReconcilePaused, status.CurrentStatus},
		{"Unknown", conditions.ReasonReconcileGracefullyPaused, status.CurrentStatus},
		{"False", conditions.ReasonReconcilePaused, status.InProgressStatus},
		{"True", conditions.ReasonReconcilePaused, status.CurrentStatus},
	}
	for _, c := range cases {
		if got := verdict(t, krateoCR(ready(c.st, c.reason))); got != c.want {
			t.Errorf("Ready=%s/%s: %s, want %s", c.st, c.reason, got, c.want)
		}
	}
	if conditions.IsDeliberateReadyReason("True", conditions.ReasonReconcilePaused) {
		t.Error("Ready=True/ReconcilePaused is in the deliberate table; it is Current through the True rule")
	}
	if len(conditions.DeliberateReadyReasons()) == 0 {
		t.Fatal("the deliberate table is empty")
	}
	for _, r := range conditions.DeliberateReadyReasons() {
		if got := verdict(t, krateoCR(ready(r.Status, r.Reason))); got != status.CurrentStatus {
			t.Errorf("table row %s/%s: %s, want Current", r.Status, r.Reason, got)
		}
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

// TestKrateoStatusUnavailableWaits: Unavailable is transient (plumbing v1.132.0 dropped it from the terminal
// table), so False/Unavailable and Unknown/Unavailable wait instead of failing fast, with the observed
// generation current and no judged-annotations stamp.
func TestKrateoStatusUnavailableWaits(t *testing.T) {
	for _, st := range []string{"False", "Unknown"} {
		u := krateoCR(ready(st, "Unavailable"))
		u.Object["metadata"].(map[string]any)["generation"] = int64(3)
		u.Object["status"].(map[string]any)["observedGeneration"] = int64(3)
		if got := verdict(t, u); got != status.InProgressStatus {
			t.Errorf("Ready=%s/Unavailable: %s, want InProgress", st, got)
		}
	}
}

// TestKrateoStatusPolicyInvalidIsFailed: ManagementPolicyInvalid and DeletionPolicyInvalid are terminal when
// Ready is False (plumbing v1.130.0).
func TestKrateoStatusPolicyInvalidIsFailed(t *testing.T) {
	for _, reason := range []string{"ManagementPolicyInvalid", "DeletionPolicyInvalid"} {
		if got := verdict(t, krateoCR(ready("False", reason))); got != status.FailedStatus {
			t.Errorf("Ready=False/%s: %s, want Failed", reason, got)
		}
	}
}

// TestKrateoStatusCompositionDefinitionPermanentCausesAreFailed: the five permanent core-provider causes
// (plumbing v1.134.0) are terminal only under Ready=False; under Ready=Unknown they keep waiting.
func TestKrateoStatusCompositionDefinitionPermanentCausesAreFailed(t *testing.T) {
	for _, reason := range []string{"ChartUnreadable", "ScaledToZeroUndeclared", "ControllerRolloutFailed", "ControllerNotRunning", "ServedVersionRefused"} {
		if got := verdict(t, krateoCR(ready("False", reason))); got != status.FailedStatus {
			t.Errorf("Ready=False/%s: %s, want Failed", reason, got)
		}
		if got := verdict(t, krateoCR(ready("Unknown", reason))); got == status.FailedStatus || got != status.InProgressStatus {
			t.Errorf("Ready=Unknown/%s: %s, want InProgress (terminal only under False)", reason, got)
		}
	}
}

// TestKrateoStatusChartDigestNotEnforceableFailsFast: ChartDigestNotEnforceable (plumbing v1.136.0,
// core-provider#846) is terminal only under Ready=False; under Ready=Unknown the wait keeps waiting.
func TestKrateoStatusChartDigestNotEnforceableFailsFast(t *testing.T) {
	if got := verdict(t, krateoCR(ready("False", "ChartDigestNotEnforceable"))); got != status.FailedStatus {
		t.Errorf("Ready=False/ChartDigestNotEnforceable: %s, want Failed", got)
	}
	if got := verdict(t, krateoCR(ready("Unknown", "ChartDigestNotEnforceable"))); got != status.InProgressStatus {
		t.Errorf("Ready=Unknown/ChartDigestNotEnforceable: %s, want InProgress (terminal only under False)", got)
	}
}

// TestKrateoStatusCompositionCRDTooLargeFailsFast: CompositionCRDTooLarge (plumbing v1.141.0,
// core-provider#880) is terminal only under Ready=False; under Ready=Unknown the wait keeps waiting.
func TestKrateoStatusCompositionCRDTooLargeFailsFast(t *testing.T) {
	if got := verdict(t, krateoCR(ready("False", "CompositionCRDTooLarge"))); got != status.FailedStatus {
		t.Errorf("Ready=False/CompositionCRDTooLarge: %s, want Failed", got)
	}
	if got := verdict(t, krateoCR(ready("Unknown", "CompositionCRDTooLarge"))); got != status.InProgressStatus {
		t.Errorf("Ready=Unknown/CompositionCRDTooLarge: %s, want InProgress (terminal only under False)", got)
	}
}

// TestKrateoStatusChildrenForbiddenIsFailed: ChildrenForbidden (plumbing v1.134.0) is terminal under any
// non-True status; the cdc writes it as Ready=Unknown.
func TestKrateoStatusChildrenForbiddenIsFailed(t *testing.T) {
	for _, st := range []string{"Unknown", "False"} {
		if got := verdict(t, krateoCR(ready(st, "ChildrenForbidden"))); got != status.FailedStatus {
			t.Errorf("Ready=%s/ChildrenForbidden: %s, want Failed", st, got)
		}
	}
}

// TestKrateoStatusUnavailableStillWaitsAtFalse: control for plumbing v1.134.0, which split the permanent
// causes out of Unavailable: Ready=False/Unavailable stays transient.
func TestKrateoStatusUnavailableStillWaitsAtFalse(t *testing.T) {
	if got := verdict(t, krateoCR(ready("False", "Unavailable"))); got != status.InProgressStatus {
		t.Errorf("Ready=False/Unavailable: %s, want InProgress", got)
	}
}

// TestKrateoStatusDispatchedButNotObservedStillWaits: plumbing v1.135.0 removed DispatchedButNotObserved
// from the terminal table (plumbing#287, #288). rest-dynamic-controller keeps observing after it escalates
// and clears the reason with no edit when the correlation token appears, so the wait keeps waiting.
func TestKrateoStatusDispatchedButNotObservedStillWaits(t *testing.T) {
	u := krateoCR(ready("False", "DispatchedButNotObserved"))
	u.Object["metadata"].(map[string]any)["generation"] = int64(3)
	u.Object["status"].(map[string]any)["observedGeneration"] = int64(3)
	got := verdict(t, u)
	if got == status.FailedStatus {
		t.Errorf("Ready=False/DispatchedButNotObserved: %s, want not Failed (plumbing#287: the controller keeps observing and clears the reason itself)", got)
	}
	if got != status.InProgressStatus {
		t.Errorf("Ready=False/DispatchedButNotObserved: %s, want InProgress (plumbing#287)", got)
	}
}

// TestKrateoStatusNotObservedIsInProgress: Unknown/NotObserved (plumbing v1.131.0) is in neither table, so
// the wait keeps waiting.
func TestKrateoStatusNotObservedIsInProgress(t *testing.T) {
	if got := verdict(t, krateoCR(ready("Unknown", conditions.ReasonNotObserved))); got != status.InProgressStatus {
		t.Errorf("Ready=Unknown/NotObserved: %s, want InProgress", got)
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
	err error
}

func (f *fakeWaiter) WatchUntilReady(kube.ResourceList, time.Duration) error { return f.err }

// hookOnlyNoop stands in for Helm's hookOnlyWaiter: it answers every wait with nil.
type hookOnlyNoop struct{}

func (hookOnlyNoop) Wait(kube.ResourceList, time.Duration) error            { return nil }
func (hookOnlyNoop) WaitWithJobs(kube.ResourceList, time.Duration) error    { return nil }
func (hookOnlyNoop) WatchUntilReady(kube.ResourceList, time.Duration) error { return nil }
func (hookOnlyNoop) WaitForDelete(kube.ResourceList, time.Duration) error   { return nil }

// TestHookOnlyWaiterAsksForItsObjectsByName: a hook goes to a status watcher for one name, and nothing is
// waited for once the time is over.
func TestHookOnlyWaiterAsksForItsObjectsByName(t *testing.T) {
	list := kube.ResourceList{{Name: "a"}, {Name: "b"}}
	var asked []string
	still := &fakeWaiter{err: errors.New("still there")}
	w := &namedWaiter{Waiter: hookOnlyNoop{}, build: func(name string) (kube.Waiter, error) { asked = append(asked, name); return still, nil }}
	if err := w.WatchUntilReady(list, time.Second); !errors.Is(err, still.err) || strings.Count(err.Error(), "still there") != 2 {
		t.Errorf("WatchUntilReady = %v, want the status watcher's answer for each object", err)
	}
	if got := strings.Join(asked, " "); got != "a b" {
		t.Errorf("asked for %q, want a b", got)
	}
	if err := w.Wait(list, time.Second); err != nil {
		t.Errorf("Wait under hookOnly must stay a no-op: %v", err)
	}
	var cancel context.CancelFunc
	w.ctx, cancel = context.WithCancel(context.Background())
	cancel()
	asked = nil
	if err := w.WatchUntilReady(list, time.Second); !errors.Is(err, context.Canceled) || len(asked) != 0 {
		t.Errorf("after the cancellation: %v, asked for %v, want an error and no question", err, asked)
	}
	bad := &namedWaiter{Waiter: hookOnlyNoop{}, build: func(string) (kube.Waiter, error) { return nil, errors.New("no mapper") }}
	if err := bad.WatchUntilReady(list, time.Second); err == nil {
		t.Error("a waiter that cannot be built must fail the wait, not return nil")
	}
}

// deleteList is one ConfigMap per name, read from a server that answers with codes: per name, the status
// of each request in turn, the last one for good.
func deleteList(t *testing.T, codes map[string][]int) (kube.ResourceList, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		name := path.Base(r.URL.Path)
		code := codes[name][0]
		if len(codes[name]) > 1 {
			codes[name] = codes[name][1:]
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code == http.StatusOK {
			fmt.Fprintf(w, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":%q,"deletionTimestamp":"2027-01-01T00:00:00Z","finalizers":["example.com/held"]}}`, name)
			return
		}
		reason := map[int]metav1.StatusReason{404: metav1.StatusReasonNotFound, 403: metav1.StatusReasonForbidden}[code]
		fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":%q,"code":%d,"message":"answer %d"}`, reason, code, code)
	}))
	t.Cleanup(srv.Close)
	gv := schema.GroupVersion{Version: "v1"}
	rc, err := rest.RESTClientFor(&rest.Config{Host: srv.URL, APIPath: "/api", ContentConfig: rest.ContentConfig{
		GroupVersion: &gv, NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer}})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(codes))
	for n := range codes {
		names = append(names, n)
	}
	sort.Strings(names)
	var list kube.ResourceList
	for _, n := range names {
		list = append(list, &resource.Info{Client: rc, Namespace: "ns", Name: n, Mapping: &meta.RESTMapping{
			Resource: gv.WithResource("configmaps"), GroupVersionKind: gv.WithKind("ConfigMap"), Scope: meta.RESTScopeNamespace}})
	}
	return list, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), asked...) }
}

func TestWaitForDelete(t *testing.T) {
	defer func(d time.Duration) { deletePoll = d }(deletePoll)
	deletePoll = 10 * time.Millisecond
	wait := func(ctx context.Context, l kube.ResourceList, d time.Duration) error {
		return (&namedWaiter{Waiter: hookOnlyNoop{}, ctx: ctx}).WaitForDelete(l, d)
	}
	bg := context.Background()

	t.Run("until each is gone, asking only for what is left", func(t *testing.T) {
		list, asked := deleteList(t, map[string][]int{"a": {404}, "b": {200, 200, 404}})
		if err := wait(bg, list, time.Minute); err != nil {
			t.Fatal(err)
		}
		a, b := "GET /api/v1/namespaces/ns/configmaps/a", "GET /api/v1/namespaces/ns/configmaps/b"
		if got, want := strings.Join(asked(), "\n"), strings.Join([]string{a, b, b, b}, "\n"); got != want {
			t.Errorf("asked:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("every object left is named at the time limit", func(t *testing.T) {
		// The last reads fail. They must not replace what is known.
		list, _ := deleteList(t, map[string][]int{"a": {200}, "b": {404}, "c": {200, 500}})
		we := waitErrorOf(wait(bg, list, 200*time.Millisecond))
		if we == nil || we.Phase != WaitPhaseDelete || !we.TimedOut ||
			strings.Join(we.Resources, " ") != "ConfigMap/ns/a (Terminating) ConfigMap/ns/c (Terminating)" {
			t.Errorf("got %+v, want a and c after a timeout", we)
		}
	})
	t.Run("a refused read is an error, at once", func(t *testing.T) {
		list, asked := deleteList(t, map[string][]int{"a": {403}, "b": {200, 404}})
		start := time.Now()
		err := wait(bg, list, time.Minute)
		if err == nil || !strings.Contains(err.Error(), "ConfigMap/ns/a") || strings.Contains(err.Error(), "ConfigMap/ns/b") {
			t.Errorf("err = %v, want one that names a only", err)
		}
		if time.Since(start) > 30*time.Second || len(asked()) != 3 {
			t.Errorf("%d requests in %s, want 3 without waiting for the time limit", len(asked()), time.Since(start))
		}
	})
	t.Run("a failed read is asked again", func(t *testing.T) {
		list, _ := deleteList(t, map[string][]int{"a": {500, 404}})
		if err := wait(bg, list, time.Minute); err != nil {
			t.Errorf("gone at the second look: %v", err)
		}
		list, _ = deleteList(t, map[string][]int{"a": {500}})
		if we := waitErrorOf(wait(bg, list, 200*time.Millisecond)); we == nil || len(we.Resources) != 1 {
			t.Errorf("never answered: %+v, want an error that names the object", we)
		}
	})
	t.Run("a cancelled operation ends the wait", func(t *testing.T) {
		list, _ := deleteList(t, map[string][]int{"a": {200}})
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(50*time.Millisecond, cancel)
		err := wait(ctx, list, time.Minute)
		if we := waitErrorOf(err); !errors.Is(err, context.Canceled) || we == nil || we.TimedOut {
			t.Errorf("err = %v, want the cancellation and the object's name", err)
		}
	})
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

func withGen(u *unstructured.Unstructured, gen, observed int64) *unstructured.Unstructured {
	u.SetGeneration(gen)
	if observed >= 0 {
		_ = unstructured.SetNestedField(u.Object, observed, "status", "observedGeneration")
	}
	return u
}

// TestKrateoStatusStaleReadyIsInProgress: the generation check comes first. A Ready=True written for an
// older spec (observedGeneration < generation) is InProgress, whatever Ready says, even a terminal
// False; once the child observed the current generation Ready is read as before; with no
// observedGeneration the freshness is unknown and Ready is read as it stands.
func TestKrateoStatusStaleReadyIsInProgress(t *testing.T) {
	stale := withGen(krateoCR(ready("True", "Available")), 3, 2)
	if got := verdict(t, stale); got != status.InProgressStatus {
		t.Errorf("Ready=True with observedGeneration 2 < generation 3: %s, want InProgress", got)
	}
	if got := verdict(t, withGen(krateoCR(ready("False", "CreateFailed")), 3, 2)); got != status.InProgressStatus {
		t.Errorf("a terminal Ready written for an older generation: %s, want InProgress (it describes the old spec)", got)
	}
	if got := verdict(t, withGen(krateoCR(ready("True", "Available")), 3, 3)); got != status.CurrentStatus {
		t.Errorf("Ready=True with observedGeneration == generation: %s, want Current", got)
	}
	if got := verdict(t, withGen(krateoCR(ready("False", "CreateFailed")), 3, 3)); got != status.FailedStatus {
		t.Errorf("a terminal Ready for the current generation: %s, want Failed", got)
	}
	if got := verdict(t, withGen(krateoCR(ready("True", "Available")), 3, -1)); got != status.CurrentStatus {
		t.Errorf("Ready=True with no observedGeneration (freshness unknown): %s, want Current", got)
	}
}

// TestKrateoStatusNotYetReported: neither observedGeneration nor Ready. On a kind whose CRD carries the
// readiness label that is a child nobody reconciled yet (InProgress); on one without it kstatus' default
// (Current). The label is NOT asked when the object already says
// something, and an unanswerable question is not read as ready.
func TestKrateoStatusNotYetReported(t *testing.T) {
	asked := 0
	with := func(sub bool, err error) func() (bool, error) {
		return func() (bool, error) { asked++; return sub, err }
	}
	run := func(u *unstructured.Unstructured, f func() (bool, error)) status.Status {
		res, e := krateoStatus(u, f)
		if e != nil {
			t.Fatal(e)
		}
		return res.Status
	}
	if got := run(krateoCR(), with(true, nil)); got != status.InProgressStatus {
		t.Errorf("no status, CRD carries the label: %s, want InProgress", got)
	}
	if got := run(krateoCR(), with(false, nil)); got != status.CurrentStatus {
		t.Errorf("no status, CRD without the label: %s, want Current", got)
	}
	if got := run(krateoCR(), with(false, errors.New("forbidden"))); got != status.InProgressStatus {
		t.Errorf("CRD unreadable: %s, want InProgress, never Current", got)
	}
	if asked != 3 {
		t.Fatalf("asked %d times, want 3", asked)
	}
	for name, u := range map[string]*unstructured.Unstructured{
		"a Ready condition":     krateoCR(ready("True", "Available")),
		"observedGeneration":    withGen(krateoCR(), 1, 1),
		"a non-Ready condition": krateoCR(map[string]any{"type": "Synced", "status": "True"}),
	} {
		before := asked
		_ = run(u, with(true, nil))
		if name == "a non-Ready condition" {
			if asked != before+1 {
				t.Errorf("%s alone says nothing about Ready: the CRD must be asked", name)
			}
			continue
		}
		if asked != before {
			t.Errorf("%s: the CRD was asked although the object already reports", name)
		}
	}
}

// TestKrateoReaderDecidesFromTheCRD: through the reader, the verdict follows the CRD's readiness label,
// not the object and not the CRD's status subresource (both CRDs here declare one): an unlabelled kind
// reads Current with or without a status, a labelled kind with an empty status is not yet reported.
// The CRD is read once per GroupVersionKind, the unlabelled answer cached too.
func TestKrateoReaderDecidesFromTheCRD(t *testing.T) {
	gv := schema.GroupVersion{Group: "x.krateo.io", Version: "v1"}
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	for _, k := range []string{"WithStatus", "NoStatus"} {
		m.AddSpecific(gv.WithKind(k), gv.WithResource(strings.ToLower(k)+"s"), gv.WithResource(strings.ToLower(k)), meta.RESTScopeNamespace)
	}
	reads := map[string]int{}
	r := newKrateoStatusReader(func() (meta.RESTMapper, error) { return m, nil }, nil)
	r.crdFn = func(_ context.Context, name string) (*unstructured.Unstructured, error) {
		reads[name]++
		// Both CRDs declare a status subresource; only the labelled one reports readiness.
		ver := map[string]any{"name": "v1", "subresources": map[string]any{"status": map[string]any{}}}
		crd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"versions": []any{ver}}}}
		if name == "withstatuss.x.krateo.io" {
			crd.SetLabels(map[string]string{conditions.LabelReportsReadiness: conditions.LabelReportsReadinessValue})
		}
		return crd, nil
	}
	obj := func(kind string, st map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "x.krateo.io/v1", "kind": kind, "metadata": map[string]any{"name": "o", "namespace": "ns"}}}
		if st != nil {
			u.Object["status"] = st
		}
		return u
	}
	read := func(u *unstructured.Unstructured) status.Status {
		rs, err := r.ReadStatusForObject(context.Background(), nil, u)
		if err != nil {
			t.Fatal(err)
		}
		return rs.Status
	}
	for i := 0; i < 2; i++ {
		if got := read(obj("WithStatus", map[string]any{})); got != status.InProgressStatus {
			t.Errorf("empty status on a kind whose CRD carries the readiness label: %s, want InProgress", got)
		}
		if got := read(obj("NoStatus", map[string]any{"note": "a controller-less kind that happens to carry a status"})); got != status.CurrentStatus {
			t.Errorf("a status on a kind whose CRD has a status subresource but no label: %s, want Current", got)
		}
		if got := read(obj("NoStatus", nil)); got != status.CurrentStatus {
			t.Errorf("no status on a kind whose CRD has a status subresource but no label: %s, want Current", got)
		}
	}
	if reads["withstatuss.x.krateo.io"] != 1 || reads["nostatuss.x.krateo.io"] != 1 {
		t.Errorf("CRD reads %v, want one per kind (cached)", reads)
	}
}

func TestKrateoReaderNamesTheGrantOnForbidden(t *testing.T) {
	gv := schema.GroupVersion{Group: "x.krateo.io", Version: "v1"}
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	m.AddSpecific(gv.WithKind("Widget"), gv.WithResource("widgets"), gv.WithResource("widget"), meta.RESTScopeNamespace)
	reads := 0
	var crdErr error
	r := newKrateoStatusReader(func() (meta.RESTMapper, error) { return m, nil }, nil)
	r.crdFn = func(context.Context, string) (*unstructured.Unstructured, error) {
		reads++
		return nil, crdErr
	}
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "x.krateo.io/v1", "kind": "Widget", "metadata": map[string]any{"name": "o", "namespace": "ns"}}}
	msg := func() string {
		rs, err := r.ReadStatusForObject(context.Background(), nil, u)
		if err != nil {
			t.Fatal(err)
		}
		if rs.Status != status.InProgressStatus {
			t.Fatalf("status %s, want InProgress", rs.Status)
		}
		return rs.Message
	}
	crdErr = apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "widgets.x.krateo.io", errors.New("denied"))
	want := "missing RBAC: get customresourcedefinitions.apiextensions.k8s.io/widgets.x.krateo.io; required to tell whether Widget.x.krateo.io reports readiness"
	if got := msg(); got != want {
		t.Errorf("Forbidden message %q, want %q", got, want)
	}
	msg()
	if reads != 2 {
		t.Errorf("CRD reads %d, want 2: an error is not cached, each poll asks again", reads)
	}
	crdErr = errors.New("boom")
	got := msg()
	if strings.Contains(got, "missing RBAC") || !strings.Contains(got, "cannot tell whether this kind reports readiness") || !strings.Contains(got, "boom") {
		t.Errorf("other errors keep the generic text with the API error, got %q", got)
	}
}

// stamped returns u with status.observedAnnotationsDigest set to v and its annotations to ann.
func stamped(u *unstructured.Unstructured, ann map[string]string, v any) *unstructured.Unstructured {
	u.SetAnnotations(ann)
	st, _ := u.Object["status"].(map[string]any)
	if st == nil {
		st = map[string]any{}
		u.Object["status"] = st
	}
	if v != nil {
		st[conditions.StatusFieldObservedAnnotationsDigest] = v
	}
	return u
}

// TestKrateoStatusJudgedAnnotationsStamp: judged-annotations stamp (2026-12-05).
func TestKrateoStatusJudgedAnnotationsStamp(t *testing.T) {
	const mp = "krateo.io/management-policy"
	live := map[string]string{mp: "Observe"}
	liveDigest := conditions.JudgedAnnotationsDigest(live)
	oldDigest := conditions.JudgedAnnotationsDigest(nil)
	if liveDigest == oldDigest {
		t.Fatal("management-policy must be a judged annotation, or the mismatch cases test nothing")
	}
	verdicts := []struct {
		name string
		cond map[string]any
		want status.Status // the verdict with no stamp or an equal one
	}{
		{"Ready=True", ready("True", "Available"), status.CurrentStatus},
		{"terminal HooksMayNotHaveRun", ready("False", "HooksMayNotHaveRun"), status.FailedStatus},
		{"deliberate ReconcilePaused", ready("Unknown", "ReconcilePaused"), status.CurrentStatus},
	}
	for _, v := range verdicts {
		t.Run(v.name, func(t *testing.T) {
			if got := verdict(t, stamped(krateoCR(v.cond), live, nil)); got != v.want {
				t.Errorf("stamp absent: %s, want %s", got, v.want)
			}
			if got := verdict(t, stamped(krateoCR(v.cond), live, "")); got != v.want {
				t.Errorf("stamp empty (absent): %s, want %s", got, v.want)
			}
			if got := verdict(t, stamped(krateoCR(v.cond), live, liveDigest)); got != v.want {
				t.Errorf("stamp equal: %s, want %s", got, v.want)
			}
			if got := verdict(t, stamped(krateoCR(v.cond), live, oldDigest)); got != status.InProgressStatus {
				t.Errorf("stamp mismatched: %s, want InProgress", got)
			}
			// An unlisted annotation edited after the stamp changes nothing.
			withUnlisted := map[string]string{mp: "Observe", "krateo.io/drift-repeats": "3"}
			if conditions.IsJudgedAnnotation("krateo.io/drift-repeats") {
				t.Fatal("krateo.io/drift-repeats is judged now: pick another unlisted annotation")
			}
			if got := verdict(t, stamped(krateoCR(v.cond), withUnlisted, liveDigest)); got != v.want {
				t.Errorf("unlisted annotation added: %s, want %s", got, v.want)
			}
		})
	}

	t.Run("mismatch message names both digests", func(t *testing.T) {
		res, err := krateoStatus(stamped(krateoCR(ready("True", "Available")), live, oldDigest), func() (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("judged annotations changed since the verdict (observedAnnotationsDigest %s, live %s)", oldDigest, liveDigest)
		if res.Message != want {
			t.Errorf("message %q, want %q", res.Message, want)
		}
	})

	t.Run("rule 1 wins over a mismatched stamp", func(t *testing.T) {
		u := withGen(stamped(krateoCR(ready("True", "Available")), live, oldDigest), 3, 2)
		res, err := krateoStatus(u, func() (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != status.InProgressStatus || !strings.Contains(res.Message, "generation 3 not yet observed") {
			t.Errorf("got %s %q, want InProgress with the generation message", res.Status, res.Message)
		}
	})

	t.Run("non-string stamp is InProgress", func(t *testing.T) {
		res, err := krateoStatus(stamped(krateoCR(ready("True", "Available")), live, int64(7)), func() (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != status.InProgressStatus || !strings.Contains(res.Message, "not a string") {
			t.Errorf("got %s %q, want InProgress naming the type", res.Status, res.Message)
		}
	})
}
