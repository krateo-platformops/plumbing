package engine

import (
	"crypto/sha256"
	"encoding/json"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
)

// appliedObjects remembers, for the life of the process, what this engine applied last to each object and
// how the object looked right after. An object nobody has written since, and whose render is the same, needs
// no second apply. That is no model of what the server would do: it did it, and nothing has changed.
//
// It spares the request, and with it the admission webhooks, for objects certainlyApplied cannot decide:
// a Deployment always, because the server fills defaults into its lists. After a restart each object is
// applied once, which stores nothing when nothing differs.
//
// It lives in CachedClients, the one thing the clients of a process share. Without that nothing is
// remembered.
type appliedObjects struct {
	mu sync.Mutex
	by map[string]appliedState
}

type appliedState struct {
	render          [sha256.Size]byte
	resourceVersion string
	generation      int64
}

// maxAppliedObjects bounds the memory: about 150 bytes per object. A full map is dropped as a whole, which
// costs one apply per object.
const maxAppliedObjects = 100_000

func (a *appliedObjects) remember(render, after runtime.Object) {
	uid, st, ok := stateOf(render, after)
	if a == nil || !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.by == nil || len(a.by) >= maxAppliedObjects {
		a.by = map[string]appliedState{}
	}
	a.by[uid] = st
}

// still reports that live is as the last apply of the same render left it: at the same resourceVersion, or,
// for a kind that counts its changes in metadata.generation, at the same generation with the render's
// labels and annotations in place. A status written since does not matter, and neither changes generation.
func (a *appliedObjects) still(render, live runtime.Object) bool {
	uid, now, ok := stateOf(render, live)
	if a == nil || !ok {
		return false
	}
	a.mu.Lock()
	last, known := a.by[uid]
	a.mu.Unlock()
	if !known || last.render != now.render {
		return false
	}
	if last.resourceVersion == now.resourceVersion {
		return true
	}
	return now.generation != 0 && last.generation == now.generation && covers(metadataOf(live), metadataOf(render))
}

func stateOf(render, obj runtime.Object) (uid string, st appliedState, ok bool) {
	if obj == nil || contentOf(render) == nil {
		return "", st, false
	}
	acc, err := meta.Accessor(obj)
	if err != nil || acc.GetUID() == "" || acc.GetResourceVersion() == "" {
		return "", st, false
	}
	// Without the trace stamps, which differ on every render. Map keys are sorted, so the same render gives
	// the same bytes.
	body, err := json.Marshal(withoutTraceStamps(contentOf(render)))
	if err != nil {
		return "", st, false
	}
	return string(acc.GetUID()), appliedState{render: sha256.Sum256(body), resourceVersion: acc.GetResourceVersion(), generation: acc.GetGeneration()}, true
}

func metadataOf(obj runtime.Object) map[string]any {
	m, _ := contentOf(obj)["metadata"].(map[string]any)
	return m
}
