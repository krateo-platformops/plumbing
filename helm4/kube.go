package helm4

import (
	"context"
	"sync"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// enforcingKube is the ONE kube.Interface every action of a Client runs on. It replaces plumbing/helm/v3's
// six-interface fullKube with a wrapper that does two jobs:
//
//   - it appends, AFTER whatever options the Helm action passed, server-side apply with the Client's
//     force-conflicts and the Client's field validation. Options are applied in order and the last
//     wins, so an action that asked for client-side apply, or Helm 4's "auto" resolving to client-side
//     on a release Helm 3 installed, still sends a server-side apply. The only options that cannot
//     coexist with it (ForceReplace, three-way merge) make Helm's own check fail the call, which is
//     the right outcome: there is no path that turns server-side apply off.
//   - it records what was sent, when a sink is set, so a test (and RepairDrift's result) can show the
//     body of every apply.
type enforcingKube struct {
	kube.Interface
	// ctx is the operation's: Helm hands its wait options on as functions that nobody else can read.
	ctx        context.Context
	force      bool
	validation kube.FieldValidationDirective

	mu   sync.Mutex
	sink func(verb string, target *unstructured.Unstructured)
}

var (
	_ kube.Interface            = (*enforcingKube)(nil)
	_ kube.InterfaceWaitOptions = (*enforcingKube)(nil)
)

func (k *enforcingKube) record(verb string, list kube.ResourceList) {
	k.mu.Lock()
	sink := k.sink
	k.mu.Unlock()
	if sink == nil {
		return
	}
	for _, info := range list {
		if info == nil || info.Object == nil {
			continue
		}
		if u, ok := info.Object.(runtime.Unstructured); ok {
			sink(verb, &unstructured.Unstructured{Object: runtime.DeepCopyJSON(u.UnstructuredContent())})
		}
	}
}

func (k *enforcingKube) Create(resources kube.ResourceList, options ...kube.ClientCreateOption) (*kube.Result, error) {
	k.record("create", resources)
	options = append(options,
		kube.ClientCreateOptionServerSideApply(true, k.force),
		kube.ClientCreateOptionFieldValidationDirective(k.validation))
	return k.Interface.Create(resources, options...)
}

func (k *enforcingKube) Update(original, target kube.ResourceList, options ...kube.ClientUpdateOption) (*kube.Result, error) {
	k.record("update", target)
	options = append(options,
		kube.ClientUpdateOptionServerSideApply(true, k.force),
		kube.ClientUpdateOptionFieldValidationDirective(k.validation))
	return k.Interface.Update(original, target, options...)
}

// GetWaiterWithOptions keeps Helm's wait options reachable through the wrapper: the actions look for
// kube.InterfaceWaitOptions with a type assertion, which an embedded kube.Interface does not satisfy.
// Under hookOnly the waiter asks for its objects by name, and has the real WaitForDelete Helm's lacks
// (namedWaiter).
func (k *enforcingKube) GetWaiterWithOptions(ws kube.WaitStrategy, opts ...kube.WaitOption) (kube.Waiter, error) {
	get := func(s kube.WaitStrategy) (kube.Waiter, error) {
		if w, ok := k.Interface.(kube.InterfaceWaitOptions); ok {
			return w.GetWaiterWithOptions(s, opts...)
		}
		return k.Interface.GetWaiter(s)
	}
	w, err := get(ws)
	if err != nil || ws != kube.HookOnlyStrategy {
		return w, err
	}
	return &namedWaiter{Waiter: w, ctx: k.ctx, build: func(name string) (kube.Waiter, error) {
		if kc, ok := k.Interface.(*kube.Client); ok {
			return namedClient(kc, name).GetWaiterWithOptions(kube.StatusWatcherStrategy, opts...)
		}
		return get(kube.StatusWatcherStrategy)
	}}, nil
}
