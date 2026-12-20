package helm

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"helm.sh/helm/v3/pkg/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/jsonmergepatch"
	"k8s.io/apimachinery/pkg/util/mergepatch"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// plumbing#322: a manifest's top-level `status` is left out of the merge when the kind has a status
// subresource.

// fakeDiscovery answers ServerResourcesForGroupVersion from lists and counts the questions.
type fakeDiscovery struct {
	discovery.CachedDiscoveryInterface
	lists map[string]*metav1.APIResourceList
	asked []string
}

func (f *fakeDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	f.asked = append(f.asked, gv)
	if l, ok := f.lists[gv]; ok {
		return l, nil
	}
	return nil, errors.New("the server could not find the requested resource")
}

type fakeGetter struct {
	dc  discovery.CachedDiscoveryInterface
	err error
}

func (g *fakeGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	return g.dc, g.err
}

func (g *fakeGetter) ToRESTConfig() (*rest.Config, error)    { return nil, errors.New("unused") }
func (g *fakeGetter) ToRESTMapper() (meta.RESTMapper, error) { return nil, errors.New("unused") }

func isLive(*resource.Info) bool { return true }

func crdsList(withStatus bool) *metav1.APIResourceList {
	l := &metav1.APIResourceList{GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition"},
	}}
	if withStatus {
		l.APIResources = append(l.APIResources, metav1.APIResource{Name: "customresourcedefinitions/status", Kind: "CustomResourceDefinition"})
	}
	return l
}

func statusCRD(name string, short string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"names": map[string]interface{}{"shortNames": []interface{}{short}}},
		"status": map[string]interface{}{
			"acceptedNames": map[string]interface{}{"kind": "", "plural": ""},
			"conditions":    nil, "storedVersions": nil,
		},
	}}
}

func listOf(objs ...*unstructured.Unstructured) kube.ResourceList {
	var out kube.ResourceList
	for _, o := range objs {
		out = append(out, &resource.Info{Name: o.GetName(), Namespace: o.GetNamespace(), Object: o})
	}
	return out
}

func hasStatus(info *resource.Info) bool {
	_, has := info.Object.(*unstructured.Unstructured).Object["status"]
	return has
}

func TestWithoutStatusSubresource_StripsOriginalAndTargetNotTheSharedObject(t *testing.T) {
	stored, rendered := statusCRD("a.x.io", "a"), statusCRD("a.x.io", "b")
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	current, target := listOf(stored), listOf(rendered)

	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)

	if hasStatus(current[0]) || hasStatus(target[0]) {
		t.Fatalf("status survived: current=%v target=%v", hasStatus(current[0]), hasStatus(target[0]))
	}
	// The objects the lists were built from are the stored and rendered ones; they keep the block.
	if _, has := stored.Object["status"]; !has {
		t.Error("the stored manifest's object lost its status")
	}
	if _, has := rendered.Object["status"]; !has {
		t.Error("the rendered object lost its status")
	}
	if !reflect.DeepEqual(dc.asked, []string{"apiextensions.k8s.io/v1"}) {
		t.Errorf("discovery asked %v, want one question for the one GroupVersion", dc.asked)
	}
}

// With status gone from both sides the patch carries no status: it neither sets it nor deletes the
// live one. The control is the same three documents with status.
func TestWithoutStatusSubresource_ThePatchCarriesNoStatus(t *testing.T) {
	live := statusCRD("a.x.io", "a")
	live.Object["status"] = map[string]interface{}{
		"acceptedNames": map[string]interface{}{"kind": "Gadget", "plural": "gadgets"},
		"conditions":    []interface{}{}, "storedVersions": []interface{}{"v1"},
	}
	patchFor := func(orig, tgt *unstructured.Unstructured) string {
		o, _ := json.Marshal(orig.Object)
		n, _ := json.Marshal(tgt.Object)
		l, _ := json.Marshal(live.Object)
		p, err := jsonmergepatch.CreateThreeWayJSONMergePatch(o, n, l, mergepatch.RequireKeyUnchanged("apiVersion"))
		if err != nil {
			t.Fatal(err)
		}
		return string(p)
	}
	if got := patchFor(statusCRD("a.x.io", "a"), statusCRD("a.x.io", "a")); got == "{}" {
		t.Fatalf("control: the unstripped patch is empty (%s); the case would prove nothing", got)
	}
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	current, target := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "b"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)
	got := patchFor(current[0].Object.(*unstructured.Unstructured), target[0].Object.(*unstructured.Unstructured))
	if got != `{"spec":{"names":{"shortNames":["b"]}}}` {
		t.Errorf("patch = %s, want the spec change alone", got)
	}
	// The empty-patch decision reads the same view.
	same, err := patchIsEmpty(target[0], current[0].Object, live)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Error("a spec change was classed as no drift")
	}
	current2, target2 := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current2, target2, nil)
	if empty, err := patchIsEmpty(target2[0], current2[0].Object, live); err != nil || !empty {
		t.Errorf("settled object: empty=%v err=%v, want an empty patch", empty, err)
	}
}

func TestWithoutStatusSubresource_KeepsStatusWithoutTheSubresource(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(false)}}
	current, target := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)
	if !hasStatus(current[0]) || !hasStatus(target[0]) {
		t.Errorf("status stripped from a kind without the subresource: current=%v target=%v", hasStatus(current[0]), hasStatus(target[0]))
	}
}

// A subresource of ANOTHER kind in the same GroupVersion says nothing about this one.
func TestWithoutStatusSubresource_TheKindOwnsTheSubresource(t *testing.T) {
	l := crdsList(false)
	l.APIResources = append(l.APIResources,
		metav1.APIResource{Name: "others", Kind: "Other"}, metav1.APIResource{Name: "others/status", Kind: "Other"})
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": l}}
	current, target := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)
	if !hasStatus(target[0]) {
		t.Error("status stripped because another kind of the GroupVersion has /status")
	}
}

// Discovery that cannot answer keeps today's behaviour: nothing is stripped.
func TestWithoutStatusSubresource_DiscoveryFailureKeepsToday(t *testing.T) {
	for name, g := range map[string]*fakeGetter{
		"no discovery client":            {err: errors.New("no client")},
		"the GroupVersion is not listed": {dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{}}},
		"the kind is not listed": {dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{
			"apiextensions.k8s.io/v1": {APIResources: []metav1.APIResource{{Name: "others", Kind: "Other"}, {Name: "others/status", Kind: "Other"}}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			current, target := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "b"))
			withoutStatusSubresource(g, isLive, current, target, nil)
			if !hasStatus(current[0]) || !hasStatus(target[0]) {
				t.Errorf("status stripped without an answer from discovery: current=%v target=%v", hasStatus(current[0]), hasStatus(target[0]))
			}
		})
	}
	// A nil getter (a test fake's action configuration) is the same.
	current, target := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(nil, isLive, current, target, nil)
	if !hasStatus(target[0]) {
		t.Error("nil getter stripped")
	}
}

// Nothing carries a status: discovery is not asked at all, so the settled pass of every release
// without one adds no request.
func TestWithoutStatusSubresource_NoStatusNoQuestion(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	a, b := statusCRD("a.x.io", "a"), statusCRD("a.x.io", "a")
	delete(a.Object, "status")
	delete(b.Object, "status")
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, listOf(a), listOf(b), nil)
	if len(dc.asked) != 0 {
		t.Errorf("discovery asked %v, want no question", dc.asked)
	}
}

// The decision is the TARGET's: a render that drops the status block still has the stored one left
// out, so the live status is not deleted. Matched by identity, never by position, and an entry with
// no target is left alone (helm deletes it).
func TestWithoutStatusSubresource_MatchesByIdentityAndDecidesByTarget(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	rendered := statusCRD("a.x.io", "a")
	delete(rendered.Object, "status")
	current := listOf(statusCRD("gone.x.io", "g"), statusCRD("a.x.io", "a"))
	target := listOf(rendered)
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)
	if hasStatus(current[1]) {
		t.Error("the stored status of a target that dropped it was kept: the merge would delete the live status")
	}
	if !hasStatus(current[0]) {
		t.Error("an entry with no target was edited")
	}
}

// helm matches whatever the version: a stored entry at an older apiVersion is stripped by the
// target's decision, which is the version helm patches.
func TestWithoutStatusSubresource_StoredAtAnOlderVersion(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	old := statusCRD("a.x.io", "a")
	old.SetAPIVersion("apiextensions.k8s.io/v1beta1")
	current, target := listOf(old), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, current, target, nil)
	if hasStatus(current[0]) || hasStatus(target[0]) {
		t.Errorf("current=%v target=%v, want both stripped", hasStatus(current[0]), hasStatus(target[0]))
	}
}

// The heal merges a record against itself: one list, the same Infos.
func TestWithoutStatusSubresource_SameInfosOnBothSides(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	obj := statusCRD("a.x.io", "a")
	list := listOf(obj)
	withoutStatusSubresource(&fakeGetter{dc: dc}, isLive, list, list, nil)
	if hasStatus(list[0]) {
		t.Error("status survived")
	}
	if _, has := obj.Object["status"]; !has {
		t.Error("the shared object was edited")
	}
}

// An object the merge will CREATE is sent as rendered (Node keeps status on create): neither it nor
// the stored entry that matches it is stripped, while a live one in the same list is.
func TestWithoutStatusSubresource_ACreateKeepsItsStatus(t *testing.T) {
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	current := listOf(statusCRD("new.x.io", "a"), statusCRD("old.x.io", "a"))
	target := listOf(statusCRD("new.x.io", "a"), statusCRD("old.x.io", "a"))
	notLive := func(info *resource.Info) bool { return info.Name != "new.x.io" }
	withoutStatusSubresource(&fakeGetter{dc: dc}, notLive, current, target, nil)
	if !hasStatus(target[0]) || !hasStatus(current[0]) {
		t.Errorf("a created object was stripped: target=%v stored=%v", !hasStatus(target[0]), !hasStatus(current[0]))
	}
	if hasStatus(target[1]) || hasStatus(current[1]) {
		t.Errorf("a live object kept its status: target=%v stored=%v", hasStatus(target[1]), hasStatus(current[1]))
	}
	// No answer about liveness: today's behaviour.
	c2, t2 := listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a"))
	withoutStatusSubresource(&fakeGetter{dc: dc}, nil, c2, t2, nil)
	if !hasStatus(t2[0]) {
		t.Error("stripped without knowing the object is live")
	}
}

// The liveness answer is asked only for a target that would be stripped, so a release with no such
// object reads nothing.
func TestWithoutStatusSubresource_LivenessIsAskedOnlyWhenItWouldStrip(t *testing.T) {
	asked := 0
	ask := func(*resource.Info) bool { asked++; return true }
	noSub := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(false)}}
	withoutStatusSubresource(&fakeGetter{dc: noSub}, ask, listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "a")), nil)
	if asked != 0 {
		t.Errorf("asked %d times for a kind without the subresource", asked)
	}
	a, b := statusCRD("a.x.io", "a"), statusCRD("a.x.io", "a")
	delete(a.Object, "status")
	delete(b.Object, "status")
	withoutStatusSubresource(&fakeGetter{dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}}, ask, listOf(a), listOf(b), nil)
	if asked != 0 {
		t.Errorf("asked %d times with no status anywhere", asked)
	}
}
