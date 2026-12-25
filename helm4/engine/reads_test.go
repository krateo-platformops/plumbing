package engine

import (
	"encoding/json"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/kube"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

// core-provider#697: ReconcileResult.Reads. readsOf is the membership rule, tested here on
// constructed Infos; the envtest in reads_envtest_test.go proves the wiring on a real apiserver.

var (
	cmGVR   = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	nsGVR   = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	secGVR  = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	cmScope = apimeta.RESTScopeNamespace
)

func readsInfo(gvr schema.GroupVersionResource, scope apimeta.RESTScope, kind, ns, name, rv string) *resource.Info {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": kind,
		"metadata": map[string]interface{}{"name": name},
	}}
	if rv != "" {
		u.SetResourceVersion(rv)
	}
	return &resource.Info{Name: name, Namespace: ns, Object: u, Mapping: &apimeta.RESTMapping{Resource: gvr, Scope: scope}}
}

func readNames(rs []helmconfig.ChildRead) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Name)
	}
	return out
}

// Membership is exactly writeConfirmed's set, whatever the order and mix of children.
func TestReadsOf_MembershipEqualsWriteConfirmed(t *testing.T) {
	target := kube.ResourceList{
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "failed-patch-first", ""), // the render, never refreshed
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "skipped", "10"),
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "failed-patch-mid", ""),
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "patched", "11"),
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "created", "12"),
		readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "unattempted", ""),
	}
	got := readsOf(target)

	want := map[string]bool{}
	for _, info := range target {
		if writeConfirmed(info) {
			want[info.Name] = true
		}
	}
	if len(want) != 3 {
		t.Fatalf("control: the fixture must hold 3 confirmed children, has %d", len(want))
	}
	if len(got) != len(want) {
		t.Fatalf("Reads = %v, want exactly the writeConfirmed set %v", readNames(got), want)
	}
	for _, r := range got {
		if !want[r.Name] {
			t.Errorf("%s is in Reads but its write was not confirmed", r.Name)
		}
		if r.Object == nil || r.Object.GetResourceVersion() == "" {
			t.Errorf("%s: Object does not carry server state: %v", r.Name, r.Object)
		}
	}
}

// The identity: GVR from the mapping, "" namespace for a cluster-scoped kind, the Object as given.
func TestReadsOf_Identity(t *testing.T) {
	cm := readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "c", "1")
	// helm's builder can leave a namespace on a cluster-scoped Info: the scope decides.
	nsInfo := readsInfo(nsGVR, apimeta.RESTScopeRoot, "Namespace", "default", "team", "2")
	got := readsOf(kube.ResourceList{cm, nsInfo})
	if len(got) != 2 {
		t.Fatalf("Reads = %v, want 2", readNames(got))
	}
	if got[0].GVR != cmGVR || got[0].Namespace != "ns" || got[0].Name != "c" {
		t.Errorf("namespaced child: %+v", got[0])
	}
	if got[1].GVR != nsGVR || got[1].Namespace != "" || got[1].Name != "team" {
		t.Errorf("cluster-scoped child: %+v, want namespace \"\"", got[1])
	}
	// Ownership: the very object, no copy.
	if got[0].Object != cm.Object.(*unstructured.Unstructured) {
		t.Errorf("Object is a copy, want the Info's own object")
	}
}

// An Info that holds a server state but not as unstructured is absent, not converted; so is one
// with no mapping, which has no GVR to key by.
func TestReadsOf_NotUnstructuredOrUnmappedIsAbsent(t *testing.T) {
	typed := &corev1.ConfigMap{}
	typed.Name, typed.ResourceVersion = "typed", "5"
	typedInfo := &resource.Info{Name: "typed", Namespace: "ns", Object: typed, Mapping: &apimeta.RESTMapping{Resource: cmGVR, Scope: cmScope}}
	if !writeConfirmed(typedInfo) {
		t.Fatal("control: the typed Info must be a confirmed write, or this proves nothing")
	}
	unmapped := readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "unmapped", "6")
	unmapped.Mapping = nil
	ok := readsInfo(cmGVR, cmScope, "ConfigMap", "ns", "ok", "7")
	got := readsOf(kube.ResourceList{typedInfo, unmapped, ok})
	if names := readNames(got); len(names) != 1 || names[0] != "ok" {
		t.Errorf("Reads = %v, want only [ok]", names)
	}
}

// Reads carries Secret data. It is excluded from JSON, and so is the switch that turns it on.
func TestReads_NeverSerialized(t *testing.T) {
	sec := readsInfo(secGVR, cmScope, "Secret", "ns", "creds", "3")
	_ = unstructured.SetNestedField(sec.Object.(*unstructured.Unstructured).Object, "c3VwZXJzZWNyZXQ=", "data", "password")
	res := &helmconfig.ReconcileResult{Changed: true, Reads: readsOf(kube.ResourceList{sec})}
	if len(res.Reads) != 1 {
		t.Fatalf("control: Reads = %d, want 1 (a result with no Reads proves nothing)", len(res.Reads))
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"Reads", "c3VwZXJzZWNyZXQ=", "creds", "password"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("json.Marshal(result) contains %q: %s", leak, raw)
		}
	}
	if !strings.Contains(string(raw), `"Changed":true`) {
		t.Errorf("control: the marshal dropped the result's other fields: %s", raw)
	}
	cfgRaw, err := json.Marshal(&helmconfig.UpgradeConfig{CollectReads: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgRaw), "CollectReads") {
		t.Errorf("json.Marshal(config) contains CollectReads: %s", cfgRaw)
	}
}
