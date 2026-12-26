package helm

import (
	"net/url"
	"sync"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/openapi"
)

// openAPIV3Store is a long-lived, concurrency-safe store of per-GroupVersion OpenAPI v3 documents.
//
// WHY. Reconcile builds its target resource list with Build(..., validate=true). helm's kube client
// then asks Factory.Validator for a strict validator, which fetches the OpenAPI v3 document of every
// GroupVersion in the manifest. The Factory, its discovery client and the memory cache that
// Validator wraps around it are all created per pass, so the documents (~5 MB for a real page chart)
// were downloaded again on every resync of every composition.
//
// HOW IT STAYS CORRECT. The apiserver publishes, in the root document /openapi/v3, one entry per
// GroupVersion whose serverRelativeURL carries ?hash=<content hash>. The hash changes exactly when
// the document changes (a CRD installed, updated or removed). The store therefore:
//
//   - re-reads the ROOT document on every Paths() call (a few KB, one request per Build), so a new
//     GroupVersion or a new hash is seen by the very next pass;
//   - keys a cached document by (GroupVersion path, serverRelativeURL i.e. hash, content type), so a
//     document is fetched again only when its hash changed;
//   - never caches a document whose URL carries no hash (it cannot be proven fresh).
//
// MEMORY BOUND. After each root read the store keeps, per GroupVersion, only the documents of the
// hash the server currently publishes; entries of older hashes and of GroupVersions that
// disappeared are evicted. A document fetched for a hash that is no longer current (a racing pass)
// is returned to its caller but not stored. So memory is at most one document per (GroupVersion,
// content type) the apiserver currently publishes.
//
// A fetch error is never cached. Concurrent requests for the same key share one fetch.
type openAPIV3Store struct {
	mu      sync.Mutex
	current map[string]string // GroupVersion path -> serverRelativeURL published by the latest root read
	docs    map[openAPIDocKey]*openAPIDoc
	// fields has the kinds whose unknown fields the server checks, by the document that says so (fieldsupport.go).
	fields map[schema.GroupVersionKind]openAPIDocKey
}

type openAPIDocKey struct {
	path, url, contentType string
}

type openAPIDoc struct {
	mu   sync.Mutex // held while fetching, so concurrent callers share one fetch
	data []byte
	ok   bool
}

func newOpenAPIV3Store() *openAPIV3Store {
	return &openAPIV3Store{
		current: map[string]string{},
		docs:    map[openAPIDocKey]*openAPIDoc{},
		fields:  map[schema.GroupVersionKind]openAPIDocKey{},
	}
}

// size reports the number of stored documents (tests).
func (s *openAPIV3Store) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.docs)
}

// view returns an openapi.Client that reads the root document from delegate on every Paths() call
// and serves GroupVersion documents from the store.
func (s *openAPIV3Store) view(delegate openapi.Client) openapi.Client {
	return &storeClient{store: s, delegate: delegate}
}

type storeClient struct {
	store    *openAPIV3Store
	delegate openapi.Client
}

func (c *storeClient) Paths() (map[string]openapi.GroupVersion, error) {
	paths, err := c.delegate.Paths()
	if err != nil {
		return nil, err
	}
	out := make(map[string]openapi.GroupVersion, len(paths))
	current := make(map[string]string, len(paths))
	for p, gv := range paths {
		out[p] = &storeGroupVersion{store: c.store, path: p, delegate: gv}
		current[p] = docVersion(gv)
	}
	c.store.publish(current)
	return out, nil
}

// publish records the hashes of the latest root read and evicts every document that is not the
// current one of its GroupVersion.
func (s *openAPIV3Store) publish(current map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = current
	for k := range s.docs {
		if cur, ok := current[k.path]; !ok || cur != k.url {
			delete(s.docs, k)
		}
	}
	for gvk, k := range s.fields {
		if cur, ok := current[k.path]; !ok || cur != k.url {
			delete(s.fields, gvk)
		}
	}
}

// checksFields reports whether the document at url said that the server checks gvk's unknown fields.
func (s *openAPIV3Store) checksFields(gvk schema.GroupVersionKind, url string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fields[gvk].url == url
}

// keepChecksFields keeps that answer while the server publishes the document.
func (s *openAPIV3Store) keepChecksFields(gvk schema.GroupVersionKind, path, url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current[path] == url {
		s.fields[gvk] = openAPIDocKey{path: path, url: url}
	}
}

type storeGroupVersion struct {
	store    *openAPIV3Store
	path     string
	delegate openapi.GroupVersion
}

func (g *storeGroupVersion) ServerRelativeURL() string { return g.delegate.ServerRelativeURL() }

func (g *storeGroupVersion) Schema(contentType string) ([]byte, error) {
	u := docVersion(g.delegate)
	if !hasHash(u) {
		return g.delegate.Schema(contentType)
	}
	s := g.store
	key := openAPIDocKey{path: g.path, url: u, contentType: contentType}

	s.mu.Lock()
	d := s.docs[key]
	if d == nil {
		d = &openAPIDoc{}
		// Only a hash the server currently publishes is stored; a racing pass holding an
		// older hash fetches for itself without growing the store.
		if s.current[g.path] == u {
			s.docs[key] = d
		}
	}
	s.mu.Unlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ok {
		return d.data, nil
	}
	data, err := g.delegate.Schema(contentType)
	if err != nil {
		return nil, err
	}
	d.data, d.ok = data, true
	return data, nil
}

// docVersion is the identity of a GroupVersion document: its serverRelativeURL, which carries the
// content hash.
func docVersion(gv openapi.GroupVersion) string {
	return gv.ServerRelativeURL()
}

func hasHash(serverRelativeURL string) bool {
	u, err := url.Parse(serverRelativeURL)
	return err == nil && u.Query().Get("hash") != ""
}

// openAPIDiscovery is a CachedDiscoveryInterface whose OpenAPIV3() is the store-backed client.
// Everything else (discovery, Invalidate, Fresh) is the wrapped client's.
type openAPIDiscovery struct {
	discovery.CachedDiscoveryInterface
	openapi openapi.Client
}

func (d *openAPIDiscovery) OpenAPIV3() openapi.Client { return d.openapi }
