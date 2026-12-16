package helm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
)

// fakeOpenAPIServer is a minimal apiserver: discovery for core v1 and example.com/v1, the
// /openapi/v3 root document with a ?hash= per GroupVersion, and the per-GroupVersion documents.
// It counts every request by path.
type fakeOpenAPIServer struct {
	*httptest.Server
	mu     sync.Mutex
	hashes map[string]string // GV path ("api/v1", "apis/example.com/v1") -> hash
	kinds  map[string][]string
	counts map[string]int
}

func newFakeOpenAPIServer(t *testing.T) *fakeOpenAPIServer {
	f := &fakeOpenAPIServer{
		hashes: map[string]string{"api/v1": "A1", "apis/example.com/v1": "B1"},
		kinds: map[string][]string{
			"api/v1":              {"ConfigMap"},
			"apis/example.com/v1": {"Widget", "Gadget"},
		},
		counts: map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.counts[r.URL.Path]++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch p := r.URL.Path; {
		case p == "/api":
			fmt.Fprint(w, `{"kind":"APIVersions","versions":["v1"]}`)
		case p == "/apis":
			fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"example.com","versions":[{"groupVersion":"example.com/v1","version":"v1"}],"preferredVersion":{"groupVersion":"example.com/v1","version":"v1"}}]}`)
		case p == "/api/v1":
			fmt.Fprint(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","patch"]}]}`)
		case p == "/apis/example.com/v1":
			fmt.Fprint(w, `{"kind":"APIResourceList","groupVersion":"example.com/v1","resources":[{"name":"widgets","singularName":"widget","namespaced":true,"kind":"Widget","verbs":["get","patch"]},{"name":"gadgets","singularName":"gadget","namespaced":true,"kind":"Gadget","verbs":["get","patch"]}]}`)
		case p == "/openapi/v3":
			f.mu.Lock()
			paths := map[string]any{}
			for gv, h := range f.hashes {
				paths[gv] = map[string]string{"serverRelativeURL": "/openapi/v3/" + gv + "?hash=" + h}
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"paths": paths})
		case strings.HasPrefix(p, "/openapi/v3/"):
			gv := strings.TrimPrefix(p, "/openapi/v3/")
			f.mu.Lock()
			kinds := f.kinds[gv]
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(f.doc(gv, kinds, r.URL.Query().Get("hash")))
		default:
			http.NotFound(w, r)
		}
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// doc is an OpenAPI v3 document whose PATCH operations advertise the fieldValidation parameter, for
// each kind in kinds. The hash is echoed into info.version so a refetched document is observable.
func (f *fakeOpenAPIServer) doc(gv string, kinds []string, hash string) map[string]any {
	group, version := "", gv
	if strings.HasPrefix(gv, "apis/") {
		parts := strings.Split(strings.TrimPrefix(gv, "apis/"), "/")
		group, version = parts[0], parts[1]
	} else {
		version = strings.TrimPrefix(gv, "api/")
	}
	paths := map[string]any{}
	for _, k := range kinds {
		paths["/"+gv+"/namespaces/{namespace}/"+strings.ToLower(k)+"s/{name}"] = map[string]any{
			"patch": map[string]any{
				"x-kubernetes-group-version-kind": map[string]string{"group": group, "version": version, "kind": k},
				"parameters":                      []map[string]string{{"name": "fieldValidation", "in": "query"}},
			},
		}
	}
	return map[string]any{"openapi": "3.0.0", "info": map[string]string{"title": "t", "version": hash}, "paths": paths}
}

func (f *fakeOpenAPIServer) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[path]
}

func (f *fakeOpenAPIServer) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

const (
	gvCore   = "/openapi/v3/api/v1"
	gvWidget = "/openapi/v3/apis/example.com/v1"
	rootDoc  = "/openapi/v3"
)

const cacheManifest = `apiVersion: v1
kind: ConfigMap
metadata:
  name: cm
---
apiVersion: example.com/v1
kind: Widget
metadata:
  name: w
spec:
  anything: goes
`

// reconcileTargetBuild is what Reconcile does for its target list: a FRESH action configuration
// (so a fresh Factory, discovery client and Validator, as on every pass) and Build(..., true).
func reconcileTargetBuild(t *testing.T, c *client, manifest string) error {
	t.Helper()
	ac, err := c.newActionConfig(t.Context(), "default", c.restConfig, nil)
	if err != nil {
		t.Fatalf("newActionConfig: %v", err)
	}
	_, err = buildTargetResources(ac.KubeClient, manifest)
	return err
}

func newOpenAPITestClient(t *testing.T, f *fakeOpenAPIServer, withCachedClients bool) *client {
	t.Helper()
	cfg := &rest.Config{Host: f.URL}
	var opts []ClientOption
	if withCachedClients {
		cc, err := NewCachedClients(cfg)
		if err != nil {
			t.Fatal(err)
		}
		opts = append(opts, WithCachedClients(&cc))
	}
	c, err := NewClient(cfg, append(opts, WithNamespace("default"))...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

// Both construction paths must cache: with caller-supplied CachedClients (the store lives in them,
// so it survives the client itself) and without (the store lives in the client).
func eachConstruction(t *testing.T, fn func(t *testing.T, f *fakeOpenAPIServer, c *client)) {
	for name, with := range map[string]bool{"WithCachedClients": true, "PlainClient": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeOpenAPIServer(t)
			fn(t, f, newOpenAPITestClient(t, f, with))
		})
	}
}

func TestOpenAPICache_SecondPassFetchesNoGroupVersionDocument(t *testing.T) {
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatalf("pass 1: %v", err)
		}
		core1, widget1, root1 := f.count(gvCore), f.count(gvWidget), f.count(rootDoc)
		if core1 != 1 || widget1 != 1 {
			t.Fatalf("pass 1 must fetch each GV document once, got core=%d widget=%d", core1, widget1)
		}
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatalf("pass 2: %v", err)
		}
		t.Logf("pass1 core=%d widget=%d root=%d | after pass2 core=%d widget=%d root=%d",
			core1, widget1, root1, f.count(gvCore), f.count(gvWidget), f.count(rootDoc))
		if f.count(gvCore) != core1 || f.count(gvWidget) != widget1 {
			t.Fatalf("pass 2 refetched GV documents: core %d->%d widget %d->%d", core1, f.count(gvCore), widget1, f.count(gvWidget))
		}
		if f.count(rootDoc) <= root1 {
			t.Fatalf("the root document must be re-read every pass (new CRDs), root %d->%d", root1, f.count(rootDoc))
		}
	})
}

func TestOpenAPICache_HashChangeRefetchesThatGroupVersionOnly(t *testing.T) {
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		f.set(func() { f.hashes["apis/example.com/v1"] = "B2" })
		core, widget := f.count(gvCore), f.count(gvWidget)
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		t.Logf("after hash change: core %d->%d widget %d->%d", core, f.count(gvCore), widget, f.count(gvWidget))
		if f.count(gvCore) != core {
			t.Fatalf("an unchanged GV was refetched: %d->%d", core, f.count(gvCore))
		}
		if f.count(gvWidget) != widget+1 {
			t.Fatalf("the changed GV must be refetched exactly once: %d->%d", widget, f.count(gvWidget))
		}
		// and the old hash is evicted: a third pass fetches nothing.
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		if f.count(gvWidget) != widget+1 {
			t.Fatalf("third pass refetched: %d", f.count(gvWidget))
		}
	})
}

func TestOpenAPICache_NewGroupVersionInRootIsFetched(t *testing.T) {
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		// the first pass only knows core/v1 in the root document.
		f.set(func() { delete(f.hashes, "apis/example.com/v1") })
		cmOnly := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n"
		if err := reconcileTargetBuild(t, c, cmOnly); err != nil {
			t.Fatal(err)
		}
		// a CRD appears: the next pass must see it and fetch its document.
		f.set(func() { f.hashes["apis/example.com/v1"] = "B1" })
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatalf("new GV must be validated against its new document: %v", err)
		}
		if f.count(gvWidget) != 1 || f.count(gvCore) != 1 {
			t.Fatalf("want widget=1 core=1, got widget=%d core=%d", f.count(gvWidget), f.count(gvCore))
		}
	})
}

// The refusal for a kind the published document does not describe, and for a manifest with no kind,
// is the same error with and without the store: the store must not change what Build reports.
func TestOpenAPICache_InvalidManifestSameErrorAsUncached(t *testing.T) {
	gadget := "apiVersion: example.com/v1\nkind: Gadget\nmetadata:\n  name: g\n"
	noKind := "apiVersion: v1\nmetadata:\n  name: x\n"
	for name, manifest := range map[string]string{"kind-missing-from-document": gadget, "no-kind": noKind} {
		t.Run(name, func(t *testing.T) {
			f := newFakeOpenAPIServer(t)
			// Gadget is in discovery but not in the published document.
			f.set(func() { f.kinds["apis/example.com/v1"] = []string{"Widget"} })
			cached := newOpenAPITestClient(t, f, true)
			plain := newOpenAPITestClient(t, f, false)
			plain.openAPIStore = nil // the pre-change behaviour: no store anywhere

			want := reconcileTargetBuild(t, plain, manifest)
			if want == nil {
				t.Fatal("control: the uncached build must refuse this manifest")
			}
			for pass := 1; pass <= 2; pass++ { // pass 2 is served from the store
				got := reconcileTargetBuild(t, cached, manifest)
				if got == nil || got.Error() != want.Error() {
					t.Fatalf("pass %d: error differs\n got: %v\nwant: %v", pass, got, want)
				}
			}
			t.Logf("refused identically: %v", want)
		})
	}
}

// Concurrent reconciles each own a client (and so a rest.Config: cli-runtime mutates the config it
// is handed, which would be a race of its own, unrelated to the store) but share the cache: the
// process-wide CachedClients, or the store for clients built without them.
func TestOpenAPICache_ConcurrentPassesRaceFree(t *testing.T) {
	for name, with := range map[string]bool{"WithCachedClients": true, "PlainClient": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeOpenAPIServer(t)
			cfg := &rest.Config{Host: f.URL}
			var opts []ClientOption
			store := newOpenAPIV3Store()
			if with {
				cc, err := NewCachedClients(cfg)
				if err != nil {
					t.Fatal(err)
				}
				opts = append(opts, WithCachedClients(&cc))
			}
			var wg sync.WaitGroup
			for i := 0; i < 16; i++ {
				c, err := NewClient(cfg, append(opts, WithNamespace("default"))...)
				if err != nil {
					t.Fatal(err)
				}
				if !with {
					c.openAPIStore = store
				}
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					if i == 8 { // a hash flips while passes are running
						f.set(func() { f.hashes["apis/example.com/v1"] = "B2" })
					}
					for j := 0; j < 3; j++ {
						if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
							t.Errorf("build: %v", err)
						}
					}
				}(i)
			}
			wg.Wait()
			if n := f.count(gvCore); n != 1 {
				t.Fatalf("the unchanged core GV document was fetched %d times under concurrency, want 1", n)
			}
			t.Logf("core fetched %d, widget fetched %d (hash flipped mid-run), root read %d", f.count(gvCore), f.count(gvWidget), f.count(rootDoc))
		})
	}
}

func TestOpenAPIStore_EvictsOldHashesAndRemovedGroupVersions(t *testing.T) {
	f := newFakeOpenAPIServer(t)
	c := newOpenAPITestClient(t, f, false)
	if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
		t.Fatal(err)
	}
	if n := c.openAPIStore.size(); n != 2 {
		t.Fatalf("want 2 stored documents, got %d", n)
	}
	for _, h := range []string{"B2", "B3", "B4"} {
		f.set(func() { f.hashes["apis/example.com/v1"] = h })
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		if n := c.openAPIStore.size(); n != 2 {
			t.Fatalf("after hash %s the store holds %d documents, want 2 (old hashes evicted)", h, n)
		}
	}
	f.set(func() { delete(f.hashes, "apis/example.com/v1") })
	if err := reconcileTargetBuild(t, c, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n"); err != nil {
		t.Fatal(err)
	}
	if n := c.openAPIStore.size(); n != 1 {
		t.Fatalf("a removed GroupVersion must be evicted, store holds %d", n)
	}
}
