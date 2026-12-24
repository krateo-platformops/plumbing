package helm4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
)

// Schemas tells whether the API server can take an object as a server-side apply, without sending it.
//
// The first thing the server does with an apply is to convert the object by the schema of its kind
// (managedfields.TypeConverter). A field the kind does not declare, a list with two entries of one key and a
// value of another type end it there. Schemas does the same conversion with the schemas the server publishes
// (/openapi/v3), so it only reads. A dry run gives the same answer, but for the server it is a write: admission
// webhooks judge and count it, the audit log keeps it, and an object whose immutable fields differ from the live
// one, such as the Job an earlier hook left, is refused with all its values in the text.
//
// The zero value is ready to use. It keeps the converted schemas for a minute after the last use.
type Schemas struct {
	mu   sync.Mutex // also: one schema is read at a time, because reading takes memory
	by   map[string]managedfields.TypeConverter
	drop *time.Timer
}

const keepSchemas = time.Minute

// Served is what the server publishes at the moment.
type Served struct {
	s        *Schemas
	versions map[string]openapi.GroupVersionWithContext
}

// Read asks the server which schemas it publishes: one request. Use the result for the objects of one operation.
func (s *Schemas) Read(ctx context.Context, cfg *rest.Config) (*Served, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	versions, err := dc.OpenAPIV3WithContext(ctx).PathsWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the list of published schemas: %w", err)
	}
	return &Served{s: s, versions: versions}, nil
}

// Check returns a *FieldValidationError when the server would refuse an apply of obj for its fields. Any other
// error means that it could not be found out. No error repeats a value; for a Secret or a ConfigMap it does not
// repeat the name of the field either, because a key at the wrong depth is content.
func (v *Served) Check(ctx context.Context, obj runtime.Object) error {
	gvk := obj.GetObjectKind().GroupVersionKind()
	path := "apis/" + gvk.GroupVersion().String()
	if gvk.Group == "" {
		path = "api/" + gvk.Version
	}
	gv, ok := v.versions[path]
	if !ok {
		return fmt.Errorf("no schemas are published for %s", gvk.GroupVersion())
	}
	conv, err := v.s.converter(ctx, gv)
	if err != nil {
		return fmt.Errorf("reading the schemas of %s: %w", gvk.GroupVersion(), err)
	}
	_, err = conv.ObjectToTyped(obj)
	if err == nil {
		return nil
	}
	var found typed.ValidationErrors
	if !errors.As(err, &found) || strings.Contains(err.Error(), "schema error: ") {
		return fmt.Errorf("no schema is published for %s", gvk)
	}
	return fieldError(gvk, found)
}

func fieldError(gvk schema.GroupVersionKind, found typed.ValidationErrors) error {
	content := gvk.Group == "" && (gvk.Kind == "Secret" || gvk.Kind == "ConfigMap")
	out := &FieldValidationError{}
	var says []string
	for _, f := range found {
		path := listKey.ReplaceAllString(f.Path, "[]")
		if content {
			path = ".(name-withheld)"
		}
		why := "not of the type the schema declares"
		switch {
		case f.ErrorMessage == "field not declared in schema":
			why = f.ErrorMessage
		case strings.HasPrefix(f.ErrorMessage, "duplicate entries for key"):
			why = "two entries with the same key"
		}
		if s := path + ": " + why; !slices.Contains(says, s) {
			says = append(says, s)
			out.Fields = append(out.Fields, path)
		}
	}
	out.Err = errors.New(strings.Join(says, "; "))
	return out
}

// listKey is how a path names an entry of a list, [name="web"]: it holds a value.
var listKey = regexp.MustCompile(`\[(?:"(?:[^"\\]|\\.)*"|[^\]"])*\]`)

// converter is the one for gv as the server publishes it now: the URL holds the hash of the content.
func (s *Schemas) converter(ctx context.Context, gv openapi.GroupVersionWithContext) (managedfields.TypeConverter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drop != nil {
		s.drop.Stop()
	}
	s.drop = time.AfterFunc(keepSchemas, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.by = nil
	})
	url := gv.ServerRelativeURL()
	if c, ok := s.by[url]; ok {
		return c, nil
	}
	raw, err := gv.SchemaWithContext(ctx, "application/json")
	if err != nil {
		return nil, err
	}
	var doc struct { // without the paths, the larger part
		Components struct {
			Schemas map[string]*spec.Schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	c, err := managedfields.NewTypeConverter(doc.Components.Schemas, false)
	if err != nil {
		return nil, err
	}
	if s.by == nil {
		s.by = map[string]managedfields.TypeConverter{}
	}
	s.by[url] = c
	return c, nil
}
