// Package refused names the fields of a value that a JSON schema refuses: where each is, and what kind of fault it
// has. It decides nothing. The caller has already been refused by Helm's own check and wants to know where.
//
// Only names that the schema declares are used. A key that somebody chose (below additionalProperties or
// patternProperties, or one that isn't allowed) isn't named: the path ends at its parent. No value is ever named.
package refused

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/krateo-platformops/plumbing/helm"
)

const (
	// MaxFields limits the list. Total keeps the full number.
	MaxFields = 100
	// MaxPath limits a path, in bytes. A longer one ends at the last parent that fits.
	MaxPath = 512

	schemaURL = "file:///values.schema.json"
	global    = "global"
)

// Result is what Fields found. The zero value means that nothing can be named.
type Result struct {
	Fields []helm.RefusedField // ordered by path, then fault, without duplicates
	Total  int                 // how many there are without MaxFields
	Global bool                // the key `global` itself isn't allowed; it isn't in Fields
}

// validate is the library's check; tests replace it.
var validate = (*jsonschema.Schema).Validate

// Fields checks values against schema once more and names what is refused. prefix goes in front of every path: the
// names of the subcharts that lead to values.
//
// It opens no address: Helm refuses a $ref to a file or a host as well. When the schema doesn't compile, or the check
// finds nothing, the result is empty.
func Fields(values map[string]any, schema []byte, prefix ...string) (res Result) {
	defer func() {
		if recover() != nil { // as Helm's own check does
			res = Result{}
		}
	}()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return Result{}
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err := c.AddResource(schemaURL, doc); err != nil {
		return Result{}
	}
	s, err := c.Compile(schemaURL)
	if err != nil {
		return Result{}
	}
	verr, ok := validate(s, values).(*jsonschema.ValidationError)
	if !ok {
		return Result{}
	}
	w := walk{root: s, values: values, prefix: prefix}
	w.collect(verr)
	slices.SortFunc(w.found, func(a, b helm.RefusedField) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(string(a.Fault), string(b.Fault)))
	})
	w.found = slices.Compact(w.found)
	return Result{Total: len(w.found), Fields: w.found[:min(len(w.found), MaxFields)], Global: w.global}
}

type noLoader struct{}

func (noLoader) Load(url string) (any, error) { return nil, fmt.Errorf("not loaded: %s", url) }

type walk struct {
	root   *jsonschema.Schema
	values any
	prefix []string
	found  []helm.RefusedField
	global bool
}

func (w *walk) add(at []string, fault helm.RefusedFault, names ...string) {
	path, whole := w.declared(at)
	if whole { // names come from the schema, but only make sense below a path that is complete
		path = append(path, names...)
	}
	w.found = append(w.found, helm.RefusedField{Path: pointer(slices.Concat(w.prefix, path)), Fault: fault})
}

func (w *walk) collect(e *jsonschema.ValidationError) {
	at := e.InstanceLocation
	switch k := e.ErrorKind.(type) {
	case *kind.AnyOf, *kind.OneOf:
		// The faults of branches that weren't meant would mislead. Only when all agree on one is it named:
		// "a number or a string" is a wrong type.
		w.add(at, agreed(e))
		return
	case *kind.Required:
		for _, n := range k.Missing {
			w.add(at, helm.RefusedMissing, n)
		}
		return
	case *kind.DependentRequired:
		for _, n := range k.Missing {
			w.add(at, helm.RefusedMissing, n)
		}
		return
	case *kind.Dependency:
		for _, n := range k.Missing {
			w.add(at, helm.RefusedMissing, n)
		}
		return
	case *kind.AdditionalProperties:
		names := k.Properties
		if len(at) == 0 && slices.Contains(names, global) {
			w.global = true
			names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == global })
		}
		if len(names) > 0 {
			w.add(at, helm.RefusedNotAllowed)
		}
		return
	case *kind.FalseSchema:
		if len(at) == 1 && at[0] == global {
			w.global = true
			return
		}
		w.add(at, helm.RefusedNotAllowed)
		return
	case *kind.PropertyNames:
		if len(at) == 0 && k.Property == global {
			w.global = true
			return
		}
		w.add(at, helm.RefusedNotAllowed)
		return
	case *kind.Contains, *kind.MinContains, *kind.MaxContains, *kind.Not:
		w.add(at, helm.RefusedOther)
		return
	}
	if len(e.Causes) == 0 {
		w.add(at, faultOf(e.ErrorKind))
		return
	}
	for _, c := range e.Causes {
		w.collect(c)
	}
}

// agreed is the fault that every branch of an anyOf or oneOf has at the value itself, else RefusedOther.
func agreed(e *jsonschema.ValidationError) helm.RefusedFault {
	var fault helm.RefusedFault
	for _, c := range e.Causes {
		for len(c.Causes) == 1 {
			c = c.Causes[0]
		}
		if len(c.Causes) > 0 || !slices.Equal(c.InstanceLocation, e.InstanceLocation) {
			return helm.RefusedOther
		}
		f := faultOf(c.ErrorKind)
		if fault != "" && f != fault {
			return helm.RefusedOther
		}
		fault = f
	}
	return cmp.Or(fault, helm.RefusedOther)
}

func faultOf(k jsonschema.ErrorKind) helm.RefusedFault {
	switch k.(type) {
	case *kind.Type:
		return helm.RefusedWrongType
	case *kind.Enum, *kind.Const:
		return helm.RefusedNotInList
	case *kind.Format, *kind.Pattern, *kind.ContentEncoding, *kind.ContentMediaType, *kind.ContentSchema:
		return helm.RefusedWrongFormat
	case *kind.Minimum, *kind.Maximum, *kind.ExclusiveMinimum, *kind.ExclusiveMaximum, *kind.MultipleOf,
		*kind.MinLength, *kind.MaxLength, *kind.MinItems, *kind.MaxItems, *kind.MinProperties, *kind.MaxProperties:
		return helm.RefusedOutOfRange
	case *kind.AdditionalItems:
		return helm.RefusedNotAllowed
	}
	return helm.RefusedOther
}

// declared is the part of at that the schema names, and whether that is all of it. The index of a list entry counts as
// named.
func (w *walk) declared(at []string) (path []string, whole bool) {
	here, value := expand([]*jsonschema.Schema{w.root}), w.values
	for i, tok := range at {
		var next []*jsonschema.Schema
		switch v := value.(type) {
		case []any:
			n, err := strconv.Atoi(tok)
			if err != nil || n < 0 || n >= len(v) {
				return at[:i:i], false
			}
			value = v[n]
			for _, s := range here {
				next = append(next, entry(s, n)...)
			}
		case map[string]any:
			value = v[tok]
			named := false
			for _, s := range here {
				if p, ok := s.Properties[tok]; ok {
					named, next = true, append(next, p)
				}
			}
			if !named {
				return at[:i:i], false
			}
		default:
			return at[:i:i], false
		}
		here = expand(next)
	}
	return slices.Clip(at), true
}

// entry is what applies to entry n of a list, in the forms of the different drafts.
func entry(s *jsonschema.Schema, n int) (out []*jsonschema.Schema) {
	add := func(v any) {
		if s, ok := v.(*jsonschema.Schema); ok && s != nil {
			out = append(out, s)
		}
	}
	switch items := s.Items.(type) {
	case []*jsonschema.Schema:
		if n < len(items) {
			add(items[n])
		} else {
			add(s.AdditionalItems)
		}
	default:
		add(items)
	}
	if n < len(s.PrefixItems) {
		add(s.PrefixItems[n])
	} else {
		add(s.Items2020)
	}
	add(s.Contains)
	return out
}

// expand adds what applies to the same place: references and combined schemas. Every branch counts, because the
// question is only whether the schema names a key.
func expand(todo []*jsonschema.Schema) (out []*jsonschema.Schema) {
	seen := map[*jsonschema.Schema]bool{nil: true}
	for len(todo) > 0 {
		s := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		todo = append(todo, s.Ref, s.RecursiveRef, s.If, s.Then, s.Else)
		if s.DynamicRef != nil {
			todo = append(todo, s.DynamicRef.Ref)
		}
		todo = slices.Concat(todo, s.AllOf, s.AnyOf, s.OneOf)
		for _, d := range s.DependentSchemas {
			todo = append(todo, d)
		}
		for _, d := range s.Dependencies {
			if d, ok := d.(*jsonschema.Schema); ok {
				todo = append(todo, d)
			}
		}
	}
	return out
}

var escape = strings.NewReplacer("~", "~0", "/", "~1")

// pointer is the JSON pointer (RFC 6901) of path. The root is "".
func pointer(path []string) string {
	var b strings.Builder
	for _, tok := range path {
		tok = escape.Replace(tok)
		if b.Len()+1+len(tok) > MaxPath {
			break
		}
		b.WriteString("/" + tok)
	}
	return b.String()
}
