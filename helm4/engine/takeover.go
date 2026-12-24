package engine

import (
	"errors"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/runtime"
)

// The fields Helm 3 wrote pass to this engine's field manager before anything else is written.

// heldByHelm3 are the field managers under which Helm 3 wrote the children of a composition: Helm names
// the manager after the program, and the composition controller's program is called "controller".
var heldByHelm3 = []string{"controller"}

// takeOver hands the fields Helm 3 wrote on each live target to this engine's field manager, before the
// target is written the first time. live is brought up to date. Every write to a release's children goes
// through here first (kubeRecorder.Update, Reconcile, healFailedRelease), so no path can forget it.
func (c *client) takeOver(target kube.ResourceList, live map[string]runtime.Object) error {
	var errs []error
	for _, info := range target {
		obj := live[infoKey(info)]
		if obj == nil {
			continue
		}
		after, err := c.h4.TakeOverFields(info, obj, heldByHelm3)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		live[infoKey(info)] = after
	}
	return errors.Join(errs...)
}
