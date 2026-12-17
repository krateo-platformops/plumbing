package crdgen

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/krateo-platformops/plumbing/crdgen/schemas"
)

// Options.ValuesDefaults (core-provider#962).
//
// helm validates values.schema.json against the CR MERGED over the chart's values.yaml, while the
// generated CEL (if/then/else, dependentRequired) is evaluated on the raw CR, so a CRD could refuse
// what helm accepts. When ValuesDefaults is set, every GENERATED rule is evaluated as if against the
// merged values. The criterion is that the CRD is never stricter than helm; looser is acceptable and
// is reported as a ConstraintDropped warning.
//
// A key path p (the CEL node's values path plus the key) is "defaulted" when
//   - every parent on p is a map in ValuesDefaults,
//   - p is a key there (a null counts: helm 3.20 keeps a null from values.yaml, so the key is
//     present; see resolveDefault), and
//   - p does not pass below `items` or `additionalProperties`, which have no values path.
//
// For a defaulted p:
//   - has(self.p) is `true` (helm sees the key; "", [], {}, 0 and false are present),
//   - a read of self.p becomes (has(self.p) ? self.p : <literal>) when the default is a scalar of
//     the declared type,
//   - a read of a non-scalar default, a default of the wrong type, and any use of a nullable or
//     undeclared property cannot be expressed with merged semantics: that part of the rule is not
//     emitted and a warning names the path and the reason. It is never treated as "not defaulted",
//     which would be the stricter-than-helm case.

// vdKind is how a ValuesDefaults entry reads in a generated rule.
type vdKind int

const (
	vdNone     vdKind = iota // no usable default: the rule is generated as before
	vdPresent                // defaulted: has() is true
	vdScalar                 // defaulted, and its value can be read as lit
	vdUnusable               // defaulted, but not expressible; why says why
)

type vdResolution struct {
	kind vdKind
	lit  string
	why  string
}

// valuesOn reports whether ValuesDefaults was given (an empty map counts: it turns on the
// simplification of constant parts; a nil one leaves the output byte-identical).
func (t *transpiler) valuesOn() bool { return t.vals != nil }

// enterKey descends into property k of the current object; the returned func undoes it.
func (t *transpiler) enterKey(k string) func() {
	if !t.valuesOn() {
		return func() {}
	}
	t.vp = append(t.vp, k)
	return func() { t.vp = t.vp[:len(t.vp)-1] }
}

// suspendValues marks everything beneath items / additionalProperties as having no values path.
func (t *transpiler) suspendValues() func() {
	if !t.valuesOn() {
		return func() {}
	}
	was := t.vpOK
	t.vpOK = false
	return func() { t.vpOK = was }
}

// valueAt is the ValuesDefaults value at the current node's values path plus key, or false when
// there is none. A null leaf is found (as nil).
func (t *transpiler) valueAt(key string) (any, bool) {
	if !t.valuesOn() || !t.vpOK {
		return nil, false
	}
	path := t.vp
	if key != "" {
		path = append(append([]string(nil), t.vp...), key)
	}
	var cur any = t.vals
	for _, p := range path {
		if _, isMap := cur.(map[string]any); !isMap {
			return nil, false
		}
		next, present := cur.(map[string]any)[p]
		if !present {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func (t *transpiler) valuesPath(key string) string {
	return strings.Join(append(append([]string(nil), t.vp...), key), ".")
}

// resolveDefault classifies the ValuesDefaults entry for key under out. forRead is true when the
// rule reads the VALUE of the property (a const/enum/bound), false when it only tests presence.
func (t *transpiler) resolveDefault(out *apiextensionsv1.JSONSchemaProps, key string, forRead bool) vdResolution {
	v, ok := t.valueAt(key)
	if !ok {
		return vdResolution{}
	}
	where := fmt.Sprintf("ValuesDefaults %q", t.valuesPath(key))
	decl, declared := out.Properties[key]
	if !declared && t.allOfDecl != nil && t.allOfDepth == len(t.vp) {
		decl, declared = t.allOfDecl.Properties[key]
	}
	if !declared || decl.Nullable {
		return vdResolution{kind: vdUnusable, why: where + " is set, but the property is " +
			"nullable or not declared, so a null in the CR (which deletes the default in helm) cannot be told from the key being absent"}
	}
	if v == nil {
		// helm (3.20) keeps a null from values.yaml on merge: the key is PRESENT, with no value to read.
		// (A null in the CR deletes the default instead, but the apiserver prunes it before any rule.)
		if forRead {
			return vdResolution{kind: vdUnusable, why: where + " is null in values.yaml: the key is present in helm's merged values " +
				"but holds no value a rule can compare"}
		}
		return vdResolution{kind: vdPresent}
	}
	if !forRead {
		return vdResolution{kind: vdPresent}
	}
	switch v.(type) {
	case map[string]any, []any:
		return nonScalarDefault(where, v)
	}
	lit, why := defaultLiteral(decl, v)
	if why != "" {
		return vdResolution{kind: vdUnusable, why: where + " " + why}
	}
	return vdResolution{kind: vdScalar, lit: lit}
}

// nonScalarDefault is the verdict for a default that is a list or a map: helm merges it with the CR,
// which a CEL read of the raw value cannot reproduce, so the rule is not emitted.
func nonScalarDefault(where string, v any) vdResolution {
	kind := "a map"
	if _, ok := v.([]any); ok {
		kind = "a list"
	}
	return vdResolution{kind: vdUnusable, why: where + " is " + kind + ", which helm merges with the CR; " +
		"a rule that reads it cannot be evaluated against the merged value"}
}

// defaultLiteral renders a scalar default as a CEL literal of the declared type, or says why not.
func defaultLiteral(decl apiextensionsv1.JSONSchemaProps, v any) (string, string) {
	mismatch := func() (string, string) {
		return "", fmt.Sprintf("holds %v (%T), which does not match the declared type %q", v, v, declType(decl))
	}
	if decl.XIntOrString {
		return mismatch()
	}
	switch decl.Type {
	case schemas.TypeNameString:
		if s, ok := v.(string); ok {
			lit, _ := celLiteral(s)
			return lit, ""
		}
	case schemas.TypeNameBoolean:
		if b, ok := v.(bool); ok {
			lit, _ := celLiteral(b)
			return lit, ""
		}
	case schemas.TypeNameInteger, schemas.TypeNameNumber:
		f, ok := toFloat(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return mismatch()
		}
		if decl.Type == schemas.TypeNameInteger {
			if f != math.Trunc(f) || math.Abs(f) > 1<<53 {
				return mismatch()
			}
			return strconv.FormatInt(int64(f), 10), ""
		}
		s := strconv.FormatFloat(f, 'g', -1, 64)
		// The ternary needs both arms the same CEL type: a number property is a double.
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s, ""
	}
	return mismatch()
}

func declType(decl apiextensionsv1.JSONSchemaProps) string {
	if decl.XIntOrString {
		return "int-or-string"
	}
	if decl.Type == "" {
		return "(none)"
	}
	return decl.Type
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// ternarySel is the read of key with its default: (has(self.k) ? self.k : <lit>).
func ternarySel(key, lit string) string {
	return fmt.Sprintf("(has(self.%s) ? self.%s : %s)", key, key, lit)
}

// markSubstituted records that rule at path carries a substituted read, so the cost pass may drop it.
func (t *transpiler) markSubstituted(path, rule string) {
	if t.substituted == nil {
		t.substituted = map[hoistKey]bool{}
	}
	t.substituted[hoistKey{path, rule}] = true
}
