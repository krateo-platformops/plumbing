package crdgen

import (
	"fmt"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/krateo-platformops/plumbing/crdgen/schemas"
)

// The nested part of a then/else branch (plumbing#325): what the branch asks of an object inside the
// object that carries the if, such as
//
//	then: {properties: {caRef: {required: [name]}}}
//
// Each such property becomes a rule of its own, beside the rule of the branch's top level, so that a
// nested rule the apiserver refuses is dropped alone and everything else stays enforced.
//
// As every generated rule, it reads the values helm would see (valuesdefaults.go):
//
//   - an object that values.yaml doesn't have constrains nothing where it is absent, as JSON Schema's
//     `properties`: the rule beneath it is guarded by has();
//   - an object that values.yaml has as a map is always there for helm, so the rule holds without the
//     guard, and every read beneath it tests the whole way down;
//   - any other value there is reported and that part is not emitted.

// splitNested returns b without the properties whose schema constrains the inside of an object that
// the CRD declares, and the names of those properties. The inside of anything else stays in the
// first, where celCond reports it.
func splitNested(out *apiextensionsv1.JSONSchemaProps, b *schemas.Type) (flat *schemas.Type, nested []string) {
	for _, k := range sortedPropKeys(b.Properties) {
		if isNestedBranch(out.Properties[k], k, b.Properties[k]) {
			nested = append(nested, k)
		}
	}
	if len(nested) == 0 {
		return b, nil
	}
	c := *b
	c.Properties = make(map[string]*schemas.Type, len(b.Properties))
	for k, p := range b.Properties {
		c.Properties[k] = p
	}
	for _, k := range nested {
		delete(c.Properties, k)
	}
	return &c, nested
}

// isNestedBranch reports whether p constrains the inside of decl, an object with declared properties.
// A nullable one is not taken: a stored null is there for has(), and a read beneath it fails.
func isNestedBranch(decl apiextensionsv1.JSONSchemaProps, key string, p *schemas.Type) bool {
	return p != nil && len(p.Properties)+len(p.Required) > 0 &&
		(len(p.Type) == 0 || p.Type.Equals(schemas.TypeList{schemas.TypeNameObject})) &&
		decl.Type == schemas.TypeNameObject && len(decl.Properties) > 0 && !decl.Nullable && celIdent.MatchString(key)
}

// nestedProperty is what p asks of property key of the object at sel, as one CEL expression; "" when
// it asks nothing. above are the has() tests a read of sel needs, none where sel is known to be there.
// name is the property's path in the branch, for what is dropped.
func (t *transpiler) nestedProperty(parent apiextensionsv1.JSONSchemaProps, sel, key, name string, above []string, p *schemas.Type) (expr string, dropped []string) {
	decl := parent.Properties[key]
	rest := *p
	rest.Properties, rest.Required = nil, nil
	if preds, why := celProperty(decl, sel+"."+key, &rest); why != "" {
		dropped = append(dropped, fmt.Sprintf("property %q: %s", name, why))
	} else if len(preds) > 0 {
		dropped = append(dropped, fmt.Sprintf("property %q: a constraint on the object's own value, beside its properties", name))
	}

	v, supplied := t.valueAt(key)
	_, isMap := v.(map[string]any)
	if supplied && !isMap {
		return "", append(dropped, fmt.Sprintf("property %q: ValuesDefaults %q is not a map", name, t.valuesPath(key)))
	}
	defer t.enterKey(key)()
	here := allHold(above, "has("+sel+"."+key+")")
	if supplied {
		conj, d := t.nestedClauses(decl, sel+"."+key, name, here, p)
		return strings.Join(conj, " && "), append(dropped, d...)
	}
	conj, d := t.nestedClauses(decl, sel+"."+key, name, nil, p)
	dropped = append(dropped, d...)
	if len(conj) == 0 {
		return "", dropped
	}
	return fmt.Sprintf("(!(%s) || (%s))", strings.Join(here, " && "), strings.Join(conj, " && ")), dropped
}

// nestedClauses are the clauses of p's required and properties for the object decl at sel.
func (t *transpiler) nestedClauses(decl apiextensionsv1.JSONSchemaProps, sel, name string, above []string, p *schemas.Type) (conj, dropped []string) {
	usable := func(key string) bool {
		_, declared := decl.Properties[key]
		return declared && celIdent.MatchString(key)
	}
	for _, r := range sortedStrings(p.Required) {
		full := name + "." + r
		if !usable(r) {
			dropped = append(dropped, fmt.Sprintf("required %q: not a declared property usable in CEL", full))
			continue
		}
		switch res := t.resolveDefault(&decl, r, usePresence); res.kind {
		case vdPresent: // values.yaml supplies it: helm's required is satisfied
		case vdUnusable:
			dropped = append(dropped, fmt.Sprintf("required %q: %s", full, res.why))
		default:
			conj = append(conj, strings.Join(allHold(above, "has("+sel+"."+r+")"), " && "))
		}
	}
	for _, k := range sortedPropKeys(p.Properties) {
		full, sub := name+"."+k, p.Properties[k]
		if sub == nil {
			continue
		}
		if !usable(k) {
			dropped = append(dropped, fmt.Sprintf("property %q: not a declared property usable in CEL", full))
			continue
		}
		if isNestedBranch(decl.Properties[k], k, sub) {
			expr, d := t.nestedProperty(decl, sel, k, full, above, sub)
			dropped = append(dropped, d...)
			if expr != "" {
				conj = append(conj, expr)
			}
			continue
		}
		read := sel + "." + k
		present := strings.Join(allHold(above, "has("+read+")"), " && ")
		preds, why := celProperty(decl.Properties[k], read, sub)
		if why == "" && len(preds) > 0 {
			switch res := t.resolveDefault(&decl, k, useRead); {
			case res.kind == vdUnusable:
				why = res.why
			case res.kind == vdScalar:
				preds, why = celProperty(decl.Properties[k], fmt.Sprintf("(%s ? %s : %s)", present, read, res.lit), sub)
			case decl.Properties[k].Nullable:
				why = "the property is nullable, and a null has no value to read"
			default:
				preds = []string{"(!(" + present + ") || " + strings.Join(preds, " && ") + ")"}
			}
		}
		if why != "" {
			dropped = append(dropped, fmt.Sprintf("property %q: %s", full, why))
			continue
		}
		conj = append(conj, preds...)
	}
	return conj, dropped
}

// allHold is above and one more test, in a slice of its own.
func allHold(above []string, test string) []string {
	return append(append([]string(nil), above...), test)
}

// markNested records a nested rule, which validateDroppingHoisted may drop: without it the CRD is as
// it was before nested rules existed.
func (t *transpiler) markNested(path, rule string) {
	if t.nested == nil {
		t.nested = map[hoistKey]bool{}
	}
	t.nested[hoistKey{path, rule}] = true
}

// refusedDefault cuts the apiserver's error about a default literal down to the path of the node that
// has the default ("...properties[o].default" -> "...properties[o]").
func refusedDefault(p string) (string, bool) {
	const marker = ".default"
	for from := 0; ; {
		i := strings.Index(p[from:], marker)
		if i < 0 {
			return "", false
		}
		i += from
		if end := i + len(marker); end == len(p) || p[end] == '.' || p[end] == '[' {
			return p[:i], true
		}
		from = i + len(marker)
	}
}
