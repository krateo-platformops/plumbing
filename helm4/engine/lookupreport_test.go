package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"
)

// plumbing#322/#332: the two lookups that decide whether a strip applies (discovery of a kind's
// status subresource, and the read of the target) answer "no" on any failure. That decision is
// unchanged; these tests pin it, and pin that a failure other than NotFound is REPORTED to the
// client's debug log instead of vanishing.

var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// getServer answers GET .../customresourcedefinitions/<name> with the code in codes (default 200) and
// counts the reads per name.
type getServer struct {
	*httptest.Server
	mu    sync.Mutex
	codes map[string]int
	gets  map[string]int
}

func newGetServer(t *testing.T, codes map[string]int) *getServer {
	s := &getServer{codes: codes, gets: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		s.mu.Lock()
		s.gets[name]++
		code := s.codes[name]
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch code {
		case 0, http.StatusOK:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
				"metadata": map[string]interface{}{"name": name},
			})
		default:
			w.WriteHeader(code)
			reason := metav1.StatusReasonUnknown
			switch code {
			case http.StatusNotFound:
				reason = metav1.StatusReasonNotFound
			case http.StatusForbidden:
				reason = metav1.StatusReasonForbidden
			}
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status:   metav1.StatusFailure, Code: int32(code), Reason: reason, Message: string(reason) + " boom " + name,
			})
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *getServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.gets {
		n += c
	}
	return n
}

// info is a live-checkable CRD Info whose client talks to the server.
func (s *getServer) info(t *testing.T, obj *unstructured.Unstructured) *resource.Info {
	cfg := &rest.Config{Host: s.URL, APIPath: "/apis", ContentConfig: resource.UnstructuredPlusDefaultContentConfig()}
	cfg.GroupVersion = &schema.GroupVersion{Group: crdGVR.Group, Version: crdGVR.Version}
	c, err := rest.RESTClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &resource.Info{
		Name: obj.GetName(), Client: c, Object: obj,
		Mapping: &meta.RESTMapping{Resource: crdGVR, GroupVersionKind: obj.GroupVersionKind(), Scope: meta.RESTScopeRoot},
	}
}

type logs struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logs) logf(format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprintf(format, v...))
}

func (l *logs) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = nil
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

func TestExistsByGet_ReportsEveryFailureButNotFound(t *testing.T) {
	srv := newGetServer(t, map[string]int{"gone": 404, "denied": 403, "broken": 500})
	for _, tc := range []struct {
		name       string
		live       bool
		reportWith string // "" = nothing may be reported
	}{
		{"ok", true, ""},
		{"gone", false, ""},
		{"denied", false, "Forbidden"},
		{"broken", false, "boom broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var l logs
			exists := existsByGet(l.logf)
			info := srv.info(t, statusCRD(tc.name, "a"))
			if got := exists(info); got != tc.live {
				t.Errorf("exists = %v, want %v (the decision must not change)", got, tc.live)
			}
			got := l.all()
			switch {
			case tc.reportWith == "" && len(got) != 0:
				t.Errorf("reported %q; NotFound and success are silent", got)
			case tc.reportWith != "" && (len(got) != 1 || !strings.Contains(got[0], tc.reportWith) || !strings.Contains(got[0], tc.name)):
				t.Errorf("reports = %q, want exactly one naming %q and %q", got, tc.name, tc.reportWith)
			}
		})
	}
	// With no client or mapping the answer is "no" and nothing was looked up: silent, no panic.
	var l logs
	if existsByGet(l.logf)(&resource.Info{Name: "x"}) || existsByGet(l.logf)(nil) || len(l.all()) != 0 {
		t.Error("an Info with no client reads as not live, silently")
	}
	// A nil logf falls back to slog and must not panic.
	existsByGet(nil)(srv.info(t, statusCRD("denied", "a")))
}

func TestExistsByGet_OneReadPerTarget(t *testing.T) {
	srv := newGetServer(t, map[string]int{"gone": 404, "denied": 403})
	exists := existsByGet(nil)
	for _, name := range []string{"a", "gone", "denied"} {
		info := srv.info(t, statusCRD(name, "a"))
		first := exists(info)
		for i := 0; i < 3; i++ {
			if exists(info) != first {
				t.Errorf("%s: the answer changed between asks", name)
			}
		}
		if srv.gets[name] != 1 {
			t.Errorf("%s read %d times, want 1 (a target is read once per apply, whatever the answer)", name, srv.gets[name])
		}
	}
}

func TestSubresourceLookup_ReportsDiscoveryFailureOncePerGroupVersion(t *testing.T) {
	for name, g := range map[string]*fakeGetter{
		"no discovery client":     {err: fmt.Errorf("no client")},
		"the GroupVersion errors": {dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{}}},
	} {
		t.Run(name, func(t *testing.T) {
			var l logs
			// Two targets of one GroupVersion: asked, and reported, once.
			current := listOf(statusCRD("a.x.io", "a"), statusCRD("b.x.io", "a"))
			target := listOf(statusCRD("a.x.io", "b"), statusCRD("b.x.io", "b"))
			withoutStatusSubresource(g, isLive, current, target, l.logf)
			for _, info := range append(append(kube.ResourceList{}, current...), target...) {
				if !hasStatus(info) {
					t.Error("the decision changed: status was stripped without an answer from discovery")
				}
			}
			got := l.all()
			if len(got) != 1 || !strings.Contains(got[0], "apiextensions.k8s.io/v1") {
				t.Errorf("reports = %q, want exactly one naming the GroupVersion", got)
			}
		})
	}
	// Two GroupVersions: one report each.
	var l logs
	other := statusCRD("c.x.io", "a")
	other.SetAPIVersion("example.io/v1")
	other.SetKind("Thing")
	withoutStatusSubresource(&fakeGetter{dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{}}}, isLive,
		listOf(statusCRD("a.x.io", "a"), other), listOf(statusCRD("a.x.io", "b"), other), l.logf)
	if got := l.all(); len(got) != 2 {
		t.Errorf("reports = %q, want one per GroupVersion", got)
	}
	// An answer is not a failure.
	var ok logs
	withoutStatusSubresource(&fakeGetter{dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}}, isLive,
		listOf(statusCRD("a.x.io", "a")), listOf(statusCRD("a.x.io", "b")), ok.logf)
	if got := ok.all(); len(got) != 0 {
		t.Errorf("a successful discovery reported %q", got)
	}
}

// A Forbidden read keeps both strips off, reports once for the two of them, and reads once.
func TestStrips_ForbiddenReadKeepsObjectAsRenderedAndIsReportedOnce(t *testing.T) {
	srv := newGetServer(t, map[string]int{"a.x.io": 403})
	var l logs
	exists := existsByGet(l.logf)
	mk := func(short string) *unstructured.Unstructured {
		u := statusCRD("a.x.io", short)
		u.Object["metadata"].(map[string]interface{})["creationTimestamp"] = nil
		return u
	}
	current, target := kube.ResourceList{srv.info(t, mk("a"))}, kube.ResourceList{srv.info(t, mk("b"))}
	dc := &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}
	withoutStatusSubresource(&fakeGetter{dc: dc}, exists, current, target, l.logf)
	withoutServerOwnedMetadata(exists, current, target)
	for _, info := range append(append(kube.ResourceList{}, current...), target...) {
		u := info.Object.(*unstructured.Unstructured)
		if !hasStatus(info) || !hasServerOwnedMetadata(u) {
			t.Error("an object not known to be live must stay as rendered")
		}
	}
	if got := l.all(); len(got) != 1 || !strings.Contains(got[0], "Forbidden") {
		t.Errorf("reports = %q, want one Forbidden report", got)
	}
	if n := srv.count(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// applyKube builds the same objects for every Build, as helm's client builds them from a manifest.
type applyKube struct {
	fullKube
	build  func() kube.ResourceList
	update func(current, target kube.ResourceList)
}

func (k applyKube) Update(current, target kube.ResourceList, _ ...kube.ClientUpdateOption) (*kube.Result, error) {
	k.update(current, target)
	return &kube.Result{}, nil
}

func (k applyKube) Build(io.Reader, bool) (kube.ResourceList, error) { return k.build(), nil }

// upgradeRecord.apply on the upgrade-from-failed path reads each target ONCE for both strips: a CRD
// target carrying `status` and `creationTimestamp: null` was read twice (once per strip) before.
func TestUpgradeRecordApply_OneLiveReadServesBothStrips(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes map[string]int
		live  bool
	}{
		{"live target", nil, true},
		{"absent target", map[string]int{"a.x.io": 404}, false},
		{"forbidden read", map[string]int{"a.x.io": 403}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGetServer(t, tc.codes)
			mk := func(short string) *unstructured.Unstructured {
				u := statusCRD("a.x.io", short)
				u.Object["metadata"].(map[string]interface{})["creationTimestamp"] = nil
				return u
			}
			build := func() kube.ResourceList { return kube.ResourceList{srv.info(t, mk("b"))} }
			mem := driver.NewMemory()
			rel := &release.Release{Name: "r", Namespace: "ns", Version: 5, Info: &release.Info{Status: common.StatusFailed}}
			key := "sh.helm.release.v1.r.v5"
			if err := mem.Create(key, rel); err != nil {
				t.Fatal(err)
			}
			var l logs
			rec := &upgradeRecord{
				releaseName: "r", namespace: "ns", kube: applyKube{build: build}, driver: mem, debugLog: l.logf,
				getter: &fakeGetter{dc: &fakeDiscovery{lists: map[string]*metav1.APIResourceList{"apiextensions.k8s.io/v1": crdsList(true)}}},
				last:   rel, key: key, rendered: "unused",
			}
			original, target := kube.ResourceList{srv.info(t, mk("a"))}, build()
			var seenCurrent, seenTarget *resource.Info
			rec.kube = applyKube{build: build, update: func(c, tg kube.ResourceList) { seenCurrent, seenTarget = c[0], tg[0] }}
			_, err := rec.apply(original, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			if n := srv.count(); n != 1 {
				t.Errorf("%d live reads for one target, want 1", n)
			}
			for _, info := range []*resource.Info{seenCurrent, seenTarget} {
				u := info.Object.(*unstructured.Unstructured)
				_, hasSt := u.Object["status"]
				stripped := !hasSt && !hasServerOwnedMetadata(u)
				if stripped != tc.live {
					t.Errorf("stripped = %v, want %v", stripped, tc.live)
				}
			}
			reported := len(l.all()) == 1
			if want := tc.codes["a.x.io"] == 403; reported != want {
				t.Errorf("reports = %q, want a report only for the forbidden read", l.all())
			}
		})
	}
}
