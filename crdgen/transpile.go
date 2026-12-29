package crdgen

// Direct JSON-Schema -> structural-OpenAPI-v3 transpiler.
//
// This is the faithful replacement for the JSON-Schema -> Go-structs -> controller-gen -> CRD
// round-trip (see crdgen/docs/ref-resolution-redesign.md). It walks the parsed schema, inlines
// $refs by JSON pointer (never a folded Go identifier, so no name collisions), breaks cycles with
// x-kubernetes-preserve-unknown-fields, preserves map value schemas, keeps only constraint-only
// anyOf/oneOf (degrading true unions explicitly and locally), and copies validation keywords
// straight into a structural OpenAPI v3 schema. The result is gated on the API server's own
// validator so the generator can never emit a CRD the apiserver would reject.
//
// Selected by CRDGEN_TRANSPILER=direct (wired in crdgen.go Generate).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/gobuffalo/flect"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextinstall "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/install"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/krateo-platformops/plumbing/crdgen/schemas"
)

const (
	apiVersionDesc = "APIVersion defines the versioned schema of this representation of an object. " +
		"Servers should convert recognized schemas to the latest internal value, and may reject " +
		"unrecognized values. More info: " +
		"https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources"
	kindDesc = "Kind is a string value representing the REST resource this object represents. " +
		"Servers may infer this from the endpoint the client submits requests to. Cannot be updated. " +
		"In CamelCase. More info: " +
		"https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds"
)

// generateDirect is the direct-transpiler implementation of Generate.
func generateDirect(opts Options) ([]byte, []Warning, error) {
	target, err := resolveCELTarget(opts.MinKubernetesVersion)
	if err != nil {
		return nil, nil, err
	}
	specSchema, err := schemas.FromJSONReader(bytes.NewReader(opts.SpecSchema))
	if err != nil {
		// Before the transpiler exists, so there are no warnings to return — nil rather than an
		// empty slice, so a caller cannot read "no warnings collected" as "warnings were checked".
		return nil, nil, fmt.Errorf("parsing spec schema: %w", err)
	}

	// So a schema that contradicts itself is blamed on the schema (plumbing#36). The verdict waits
	// for the CRD: only a default that reaches it can fail generation.
	specCheck := checkDefaults("spec schema", opts.SpecSchema, specSchema)

	tr := &transpiler{refs: map[string]*schemas.Type{}, carried: map[*apiextensionsv1.JSON]*schemas.Type{}, target: target, hoisted: map[hoistKey]bool{},
		vals: opts.ValuesDefaults, vpOK: true}
	tr.collectRefs(specSchema)

	specProps := rootObject(tr.transpile((*schemas.Type)(specSchema.ObjectAsType), "spec", map[string]bool{}))
	tr.dropUntypedRules(specProps, "spec")
	tr.warnLooseRequired()
	// Give optional parents a `default: {}` when something beneath them is defaulted, so the
	// apiserver materializes the parent and the nested defaults actually apply. Runs on spec only:
	// status is written by controllers, not submitted by users, so there is no omitted-parent
	// problem to solve there.
	//
	// Every stamp is reported as a warning (plumbing#84), and Options.NoParentDefaults turns the
	// stamping off for a consumer whose `default`s describe rather than instruct.
	if !opts.NoParentDefaults {
		for _, p := range materializeDefaultedParents(specProps, "spec", tr.relaxedRequired) {
			tr.warnings = append(tr.warnings, Warning{Path: p, Kind: KindParentDefaulted,
				Message: "given default {} so its nested defaults apply when it is omitted; the apiserver " +
					"stores the defaulted values in every object that omits it (set Options.NoParentDefaults to disable)"})
		}
	}

	var statusProps *apiextensionsv1.JSONSchemaProps
	var statusCheck defaultCheck
	if len(opts.StatusSchema) > 0 {
		statusSchema, err := schemas.FromJSONReader(bytes.NewReader(opts.StatusSchema))
		if err != nil {
			return nil, tr.warnings, fmt.Errorf("parsing status schema: %w", err)
		}
		statusCheck = checkDefaults("status schema", opts.StatusSchema, statusSchema)
		st := &transpiler{refs: map[string]*schemas.Type{}, carried: tr.carried, target: target, hoisted: tr.hoisted}
		st.collectRefs(statusSchema)
		statusProps = rootObject(st.transpile((*schemas.Type)(statusSchema.ObjectAsType), "status", map[string]bool{}))
		st.dropUntypedRules(statusProps, "status")
		st.warnLooseRequired()
		tr.warnings = append(tr.warnings, st.warnings...)
	}
	statusProps = rootObject(statusProps)
	if opts.Managed {
		ws, err := mergeConditionedStatus(statusProps)
		tr.warnings = append(tr.warnings, ws...)
		if err != nil {
			return nil, tr.warnings, err
		}
	}

	crd := tr.assembleCRD(opts, specProps, statusProps)

	// BEFORE validateCRD, deliberately: the pass exists so the apiserver's own gate sees a schema
	// that can pass it. Running it after would leave the generation failing with the error the pass
	// was written to prevent.
	if n := dropUnbudgetableUniquenessRules(crd); n > 0 {
		tr.warnings = append(tr.warnings, Warning{Kind: KindConstraintDropped, Message: fmt.Sprintf(
			"dropped %d generated uniqueness rule(s): the array is bounded but an enclosing "+
				"array/map is not, and the CEL cost estimator multiplies by every ancestor bound — "+
				"the rule would be refused at any own-bound. Add maxItems/maxProperties to the "+
				"enclosing array(s) to get uniqueness enforced.", n)})
	}

	// Which input defaults reached the CRD, split by the schema they came from. Before validateCRD,
	// so a carried contradiction is reported as the input's error rather than as the apiserver's
	// refusal of it.
	surviving := map[*apiextensionsv1.JSON]bool{}
	survivingDefaults(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, surviving)
	carried := map[*schemas.Type]bool{}
	for j := range surviving {
		if n, ok := tr.carried[j]; ok {
			carried[n] = true
		}
	}
	var verdicts []defaultVerdict
	for _, c := range []defaultCheck{specCheck, statusCheck} {
		if c.schema == "" {
			continue
		}
		mine := map[*schemas.Type]bool{}
		for n := range carried {
			if _, ok := c.pointerOf[n]; ok {
				mine[n] = true
			}
		}
		verdicts = append(verdicts, c.verdict(mine))
	}
	for _, v := range verdicts {
		tr.warnings = append(tr.warnings, v.warnings...)
	}
	for _, v := range verdicts {
		if v.err != nil {
			return nil, tr.warnings, v.err
		}
	}

	if opts.Strict {
		var dropped []Warning
		for _, w := range tr.warnings {
			if w.Kind == KindConstraintDropped {
				dropped = append(dropped, w)
			}
		}
		if len(dropped) > 0 {
			return nil, tr.warnings, &StrictError{Dropped: dropped}
		}
	}

	if err := tr.validateDroppingHoisted(crd, target); err != nil {
		return nil, tr.warnings, fmt.Errorf("generated CRD failed the apiserver's own validation (%s): %w",
			refusalAttribution(verdicts...), err)
	}

	out, err := marshalManifest(crd)
	if err != nil {
		return nil, tr.warnings, fmt.Errorf("marshalling CRD: %w", err)
	}
	return append([]byte("---\n"), out...), tr.warnings, nil
}

type transpiler struct {
	refs     map[string]*schemas.Type // JSON-pointer-keyed $defs table
	warnings []Warning
	// carried maps each default copyDefault put into the CRD to the input node it came from, by the
	// identity of the *JSON it allocated (plumbing#36: only a default that survives can fail).
	carried map[*apiextensionsv1.JSON]*schemas.Type
	// target is the Kubernetes version a hoisted allOf rule is compiled for (plumbing#312).
	target celTarget
	// warnedCEL records the input nodes whose authored rules were already reported as not carried,
	// so a node reached through two walks (the allOf base copy, a member transpiled twice) warns once.
	warnedCEL map[celSite]bool
	// hoisted is every rule hoisted from an allOf member, keyed by the input path of the node it was
	// hoisted onto. The apiserver prices a rule at its position in the CRD, which the hoist check
	// cannot see, so validateDroppingHoisted removes the ones it refuses (plumbing#312).
	hoisted map[hoistKey]bool
	// substituted is every generated rule that reads a ValuesDefaults literal, keyed like hoisted.
	// The ternary raises the estimated cost, so validateDroppingHoisted may drop one the apiserver
	// refuses, with a warning, instead of failing generation (core-provider#962).
	substituted map[hoistKey]bool
	// nested is every rule about the inside of an object in a then/else branch, keyed like hoisted
	// (nestedbranch.go).
	nested map[hoistKey]bool
	// vals is Options.ValuesDefaults; vp is the values path of the node being transpiled and vpOK is
	// false beneath items / additionalProperties, which have no values path. ternary is set by the
	// rule being built when it read a substituted literal. See valuesdefaults.go.
	vals map[string]any
	// relaxedRequired is, per node path, every key requiredNotSuppliedByValues dropped from its
	// structural `required`. The ParentDefaulted stamp reads the AUTHORED required set (the kept
	// keys plus these), so values never make a parent eligible. Nil without ValuesDefaults.
	relaxedRequired map[string][]string
	vp              []string
	vpOK            bool
	ternary         bool
	// allOfDecl is the merge an allOf member is being absorbed into, valid at values-path depth
	// allOfDepth: the member declares none of the properties its rules test, the merge does.
	allOfDecl  *apiextensionsv1.JSONSchemaProps
	allOfDepth int
	// loose is every authored `required` that its own node could not hold. An allOf merge takes the
	// ones of its members (takeLooseRequired); what is left is reported (warnLooseRequired).
	loose []looseRequired
}

// looseRequired is the `required` of a node that declares no properties.
type looseRequired struct {
	out   *apiextensionsv1.JSONSchemaProps // the transpiled node, by identity
	path  string
	names []string
	lost  []string // names that ValuesDefaults does not supply: what the CRD fails to enforce
}

type hoistKey struct{ path, rule string }

// celSite is an input node reached at one path: the unit a not-carried warning is deduped on.
type celSite struct {
	n    *schemas.Type
	path string
}

// collectRefs builds the $defs table keyed by full JSON pointer. It indexes $defs at EVERY nesting
// level — root, inside another $def (e.g. #/$defs/Outer/$defs/Inner), and anywhere in the property
// tree — so a $ref to a nested $def resolves correctly. Pointers are canonicalized to the "$defs"
// spelling; a $ref written with the legacy "definitions" keyword is normalized on lookup
// (normalizeRefPointer). The structural walk never follows $ref nodes (they are leaves), so it
// terminates.
func (t *transpiler) collectRefs(s *schemas.Schema) {
	if s == nil {
		return
	}
	// Root-level $defs live on the Schema wrapper, not on the root Type.
	t.indexDefs(s.Definitions, "#")
	t.indexRefs((*schemas.Type)(s.ObjectAsType), "#")
}

// indexDefs records each entry of a $defs map under base+"/$defs/<name>" and recurses into it so its
// own nested $defs are captured too.
func (t *transpiler) indexDefs(defs schemas.Definitions, base string) {
	for name, def := range defs {
		if def == nil {
			continue
		}
		ptr := base + "/$defs/" + name
		if _, seen := t.refs[ptr]; seen {
			continue
		}
		t.refs[ptr] = def
		t.indexRefs(def, ptr)
	}
}

// indexRefs walks a node's $defs and structural children, indexing every $defs block it finds under
// its JSON pointer.
func (t *transpiler) indexRefs(node *schemas.Type, base string) {
	if node == nil {
		return
	}
	// Plain-name fragment anchors ($anchor / $dynamicAnchor) are addressable as "#<name>".
	if node.Anchor != "" {
		if _, seen := t.refs["#"+node.Anchor]; !seen {
			t.refs["#"+node.Anchor] = node
		}
	}
	if node.DynamicAnchor != "" {
		if _, seen := t.refs["#"+node.DynamicAnchor]; !seen {
			t.refs["#"+node.DynamicAnchor] = node
		}
	}
	t.indexDefs(node.Definitions, base)
	for k, p := range node.Properties {
		t.indexRefs(p, base+"/properties/"+k)
	}
	for k, p := range node.PatternProperties {
		t.indexRefs(p, base+"/patternProperties/"+k)
	}
	if node.Items != nil {
		t.indexRefs(node.Items, base+"/items")
	}
	if node.AdditionalItems != nil {
		t.indexRefs(node.AdditionalItems, base+"/additionalItems")
	}
	if node.AdditionalProperties != nil && node.AdditionalProperties.Type != nil {
		t.indexRefs(node.AdditionalProperties.Type, base+"/additionalProperties")
	}
	for i, s := range node.AllOf {
		t.indexRefs(s, fmt.Sprintf("%s/allOf/%d", base, i))
	}
	for i, s := range node.AnyOf {
		t.indexRefs(s, fmt.Sprintf("%s/anyOf/%d", base, i))
	}
	for i, s := range node.OneOf {
		t.indexRefs(s, fmt.Sprintf("%s/oneOf/%d", base, i))
	}
	if node.Not != nil {
		t.indexRefs(node.Not, base+"/not")
	}
}

// normalizeRefPointer canonicalizes a $ref to the "$defs" spelling so both #/$defs/... and the
// legacy #/definitions/... resolve against the same index.
func normalizeRefPointer(ref string) string {
	return strings.ReplaceAll(ref, "/definitions/", "/$defs/")
}

func (t *transpiler) warn(path string, kind WarningKind, reason string) {
	t.warnings = append(t.warnings, Warning{Path: path, Kind: kind, Message: reason})
}

// warnDropped reports each constraint copyScalarValidation could not express.
func (t *transpiler) warnDropped(path string, reasons []string) {
	for _, r := range reasons {
		t.warn(path, KindConstraintDropped, r)
	}
}

// transpile converts a schemas.Type node into a structural apiextensionsv1.JSONSchemaProps.
// stack holds the JSON pointers currently being resolved, for cycle detection.
func (t *transpiler) transpile(node *schemas.Type, path string, stack map[string]bool) *apiextensionsv1.JSONSchemaProps {
	if node == nil {
		return openObject()
	}

	// $ref (and the $dynamicRef/$recursiveRef static fallback): inline the target — structural
	// schemas may not contain $ref. $dynamicRef/$recursiveRef cannot be resolved by runtime scope
	// here, so we resolve them statically against the matching $dynamicAnchor/$anchor (the bootstrap
	// fallback), degrading to preserve-unknown if there is none.
	ref := node.Ref
	if ref == "" {
		ref = node.DynamicRef
	}
	if ref == "" {
		ref = node.RecursiveRef
	}
	if ref != "" {
		key := normalizeRefPointer(ref)
		target, ok := t.refs[key]
		if !ok {
			t.warn(path, KindStructureLoosened, "unresolved $ref "+ref+" -> open object")
			return openObject()
		}
		if stack[key] {
			// Cycle: break exactly at the recursion edge.
			t.warn(path, KindStructureLoosened, "cycle at "+ref+" -> preserve-unknown")
			return openObject()
		}
		stack[key] = true
		out := t.transpile(target, path, stack)
		delete(stack, key)
		if node.Description != "" && out != nil {
			out.Description = node.Description
		}
		// A $ref returns before the common keywords, so a sibling marker is honoured here.
		if isPreserved(node) && out != nil && out.Type == "object" {
			out.XPreserveUnknownFields = boolPtr(true)
		}
		return out
	}

	out := &apiextensionsv1.JSONSchemaProps{}
	if node.Description != "" {
		out.Description = node.Description
	}

	// Authored CEL under a branch that cannot be hoisted is reported before anything is built from it.
	t.warnUncarriedCEL(node, path)

	// allOf: deep-merge members onto the base node.
	if len(node.AllOf) > 0 {
		return t.transpileAllOf(node, path, stack)
	}

	// x-kubernetes-int-or-string: a structural int-or-string node carries no `type`. It arrives
	// either as the explicit extension in the input, or as a `type: ["integer","string"]` union,
	// which is the same claim written in JSON Schema's own vocabulary.
	//
	// THIS USED TO RETURN EARLY HERE, carrying only XIntOrString and Title. That silently dropped
	// `pattern`, `enum`, `default`, bounds and every other common keyword on an int-or-string node
	// — and the apiserver accepts those keywords alongside the extension, so they were both legal
	// and lost. It is now a case in the switch below, which falls through to the common-keyword
	// block like every other node.
	intOrString := node.XIntOrString || isIntOrStringUnion(node.Type) || isIntOrStringJunction(node)

	// Resolve the (possibly nullable) primary type. OAS 3.0 `nullable` and JSON Schema
	// type:["x","null"] both map to structural `nullable`.
	typ, nullable := primaryType(node.Type)

	// A union this transpiler cannot express structurally keeps its first member, which is what
	// primaryType has always done — but it no longer does so silently. `["T","null"]` is NOT this
	// case: it maps exactly onto `nullable` above and loses nothing.
	if !intOrString {
		if dropped := droppedUnionMembers(node.Type); len(dropped) > 0 {
			t.warn(path, KindAcceptanceNarrowed, fmt.Sprintf("type %v is a union this schema cannot express structurally; "+
				"keeping %q and dropping %v. A value of a dropped type will be refused by the "+
				"apiserver even though the source schema accepts it",
				[]string(node.Type), typ, dropped))
		}
	}
	if nullable || node.Nullable {
		out.Nullable = true
	}
	// Infer a type when none is declared but a value keyword implies one (const/enum/properties/
	// items/conditionals) so the node stays structural instead of degrading to an open object.
	if typ == "" {
		typ = inferType(node)
	}

	switch {
	// FIRST, because an int-or-string node is defined by what it accepts rather than by a `type`,
	// and every case below keys off `typ` — which for a union is only ever one of its members.
	case intOrString:
		out.XIntOrString = true
		// The arm that distinguishes this fix from the loss it replaces: a `pattern` or a bound on
		// an int-or-string node is legal and enforced (the apiserver applies the string keywords to
		// the string branch and leaves integers alone), so dropping them narrows nothing and loses
		// the author's constraint.
		t.warnDropped(path, copyScalarValidation(out, node))

	case len(node.Properties) > 0 || (node.AdditionalProperties != nil && node.AdditionalProperties.Type != nil):
		out.Type = "object"
		t.fillObject(out, node, path, stack)
		copyObjectValidation(out, node)

	case typ == schemas.TypeNameObject:
		// Typed object with no declared properties -> open object (accept arbitrary content).
		out.Type = "object"
		copyObjectValidation(out, node)
		t.addLooseRequired(out, node.Required, path)
		if node.AdditionalProperties != nil && node.AdditionalProperties.IsBool && node.AdditionalProperties.Bool {
			out.XPreserveUnknownFields = boolPtr(true)
		} else if node.AdditionalProperties == nil {
			out.XPreserveUnknownFields = boolPtr(true)
		} else {
			// additionalProperties:false with no properties -> empty closed object.
			out.XPreserveUnknownFields = nil
		}

	case typ == schemas.TypeNameArray:
		out.Type = "array"
		if node.Items != nil {
			out.Items = &apiextensionsv1.JSONSchemaPropsOrArray{Schema: t.transpileBelowValues(node.Items, path+"[]", stack)}
		} else {
			out.Items = &apiextensionsv1.JSONSchemaPropsOrArray{Schema: anyValue()}
		}
		copyArrayValidation(out, node)

	case typ == schemas.TypeNameString, typ == schemas.TypeNameInteger,
		typ == schemas.TypeNameNumber, typ == schemas.TypeNameBoolean:
		out.Type = typ
		out.Format = node.Format
		t.warnDropped(path, copyScalarValidation(out, node))

	default:
		// No usable type. Try a constraint-only union; else open object.
		if len(node.OneOf) > 0 || len(node.AnyOf) > 0 {
			if t.attachUnion(out, node, path, stack) {
				break
			}
		}
		if node.Not != nil {
			t.warn(path, KindConstraintDropped, "not without a typed node -> any value (constraint dropped)")
		}
		return t.untyped(out, node, path)
	}

	// Common keywords valid on any node.
	t.copyEnum(out, node, path)
	t.copyDefault(out, node, path)
	t.copyConst(out, node, path) // const -> enum (single value)
	if node.Title != "" {
		out.Title = node.Title
	}
	t.copyExample(out, node, path)
	t.passthroughExtensions(out, node) // x-kubernetes-* carried in the input schema

	// Constraint-only unions are allowed alongside a typed node. An integer|string junction is not
	// one: it IS the int-or-string the switch above already expressed, completely.
	if (len(node.OneOf) > 0 || len(node.AnyOf) > 0) && !isIntOrStringJunction(node) {
		t.attachUnion(out, node, path, stack)
	}

	// Conditional / dependency keywords: expressed as CEL where tractable, else degraded (warned).
	t.emitDependentRequired(out, node, path)
	t.emitNot(out, node, path)
	t.emitIfThenElse(out, node, path)
	t.handleUnsupported(out, node, path)

	return out
}

// transpileBelowValues transpiles a node under items / additionalProperties, which has no values path.
func (t *transpiler) transpileBelowValues(node *schemas.Type, path string, stack map[string]bool) *apiextensionsv1.JSONSchemaProps {
	restore := t.suspendValues()
	defer restore()
	return t.transpile(node, path, stack)
}

// fillObject populates an object node's properties, required, and additionalProperties (map value).
func (t *transpiler) fillObject(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type, path string, stack map[string]bool) {
	if len(node.Properties) > 0 {
		out.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
		keys := make([]string, 0, len(node.Properties))
		for k := range node.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			leave := t.enterKey(k)
			child := t.transpile(node.Properties[k], path+"."+k, stack)
			leave()
			if child != nil {
				out.Properties[k] = *child
			}
		}
	}
	if len(node.Required) > 0 {
		if req := t.structuralRequired(node.Required, path); len(req) > 0 {
			out.Required = req
		}
	}
	if node.AdditionalProperties != nil {
		switch {
		case node.AdditionalProperties.Type != nil:
			// structural schemas forbid `properties` and `additionalProperties` on the same node.
			if len(out.Properties) > 0 {
				// Keep the typed known fields; accept (untyped) extras rather than prune them.
				t.warn(path, KindStructureLoosened, "properties + additionalProperties schema -> keep properties + preserve-unknown")
				out.XPreserveUnknownFields = boolPtr(true)
			} else {
				// Pure map — value schema preserved (the old path collapsed this to RawExtension).
				out.AdditionalProperties = &apiextensionsv1.JSONSchemaPropsOrBool{
					Allows: true,
					Schema: t.transpileBelowValues(node.AdditionalProperties.Type, path+"{}", stack),
				}
			}
		case node.AdditionalProperties.IsBool && node.AdditionalProperties.Bool:
			out.XPreserveUnknownFields = boolPtr(true)
		}
	}
}

// structuralRequired is the sorted `required` the CRD states for the authored names: those
// ValuesDefaults does not supply. The others are recorded in relaxedRequired.
func (t *transpiler) structuralRequired(names []string, path string) []string {
	req, dropped := t.requiredNotSuppliedByValues(append([]string(nil), names...), path)
	if len(dropped) > 0 {
		if t.relaxedRequired == nil {
			t.relaxedRequired = map[string][]string{}
		}
		t.relaxedRequired[path] = append(t.relaxedRequired[path], dropped...)
	}
	sort.Strings(req)
	return req
}

// addLooseRequired records the `required` of a node that has no place for it.
func (t *transpiler) addLooseRequired(out *apiextensionsv1.JSONSchemaProps, names []string, path string) {
	if len(names) == 0 {
		return
	}
	l := looseRequired{out: out, path: path, names: names}
	for _, n := range names {
		if t.valuesOn() {
			if _, ok := t.valueAt(n); ok {
				continue
			}
		}
		l.lost = append(l.lost, n)
	}
	t.loose = append(t.loose, l)
}

// takeLooseRequired hands over what addLooseRequired recorded for a node.
func (t *transpiler) takeLooseRequired(out *apiextensionsv1.JSONSchemaProps) []string {
	for i, l := range t.loose {
		if l.out == out {
			t.loose = append(t.loose[:i], t.loose[i+1:]...)
			return l.names
		}
	}
	return nil
}

// warnLooseRequired reports every `required` no merge took.
func (t *transpiler) warnLooseRequired() {
	for _, l := range t.loose {
		if len(l.lost) > 0 {
			t.warn(l.path, KindConstraintDropped, fmt.Sprintf(
				"required %q on a node that declares no properties -> dropped", l.lost))
		}
	}
	t.loose = nil
}

// mergeKeywords are the validations a merge can lose, in the order a warning names them.
var mergeKeywords = []string{"type", "format", "enum", "x-kubernetes-int-or-string",
	"minimum", "exclusiveMinimum", "maximum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "pattern",
	"items", "minItems", "maxItems", "x-kubernetes-list-type",
	"additionalProperties", "minProperties", "maxProperties", "anyOf", "oneOf", "not"}

// lostInMerge names the validations of one allOf contributor that mergeAllOf does not take over. It
// takes an object's properties, required and rules, and nothing of any other type.
func lostInMerge(sub *apiextensionsv1.JSONSchemaProps) []string {
	raw, err := json.Marshal(sub)
	if err != nil {
		return nil
	}
	var set map[string]json.RawMessage
	if err := json.Unmarshal(raw, &set); err != nil {
		return nil
	}
	var lost []string
	for _, k := range mergeKeywords {
		if _, ok := set[k]; !ok || (k == "type" && sub.Type == "object") {
			continue
		}
		if k == "type" {
			k += ": " + sub.Type
		}
		lost = append(lost, k)
	}
	return lost
}

// transpileAllOf deep-merges allOf members (and the base node's own keywords) into one object, then
// carries the CEL rules (plumbing#312): the base node's own as authored, then each unconditional
// member's, in member order, hoisted onto the merged node. A member applies to the same value as its
// parent, so a rule on the member means exactly the same on the parent. A hoisted rule that the
// target's CEL environment refuses is reported as ConstraintDropped, never lost silently.
func (t *transpiler) transpileAllOf(node *schemas.Type, path string, stack map[string]bool) *apiextensionsv1.JSONSchemaProps {
	var own []apiextensionsv1.ValidationRule
	type hoist struct {
		member int
		rule   apiextensionsv1.ValidationRule
	}
	var hoisted []hoist
	out := t.mergeAllOf(node, path, stack, func(member int, rules []apiextensionsv1.ValidationRule) {
		if member < 0 {
			own = append(own, rules...)
			return
		}
		for _, r := range rules {
			hoisted = append(hoisted, hoist{member, r})
		}
	})
	out.XValidations = append(out.XValidations, own...)
	for _, h := range hoisted {
		if hasRule(out.XValidations, h.rule.Rule) {
			continue // the parent already states it (own or an earlier member's): carried once
		}
		probe := *out
		probe.XValidations = []apiextensionsv1.ValidationRule{h.rule}
		if err := t.target.checkRule(&probe); err != nil {
			t.warn(path, KindConstraintDropped, fmt.Sprintf(
				"x-kubernetes-validations rule %q in allOf/%d cannot be hoisted onto its parent: %v -> dropped", h.rule.Rule, h.member, err))
			continue
		}
		out.XValidations = append(out.XValidations, h.rule)
		if t.hoisted != nil {
			t.hoisted[hoistKey{path, h.rule.Rule}] = true
		}
	}
	return out
}

// dropUntypedRules removes the rules of every node with no type, with a warning each: the apiserver
// builds no CEL type for such a node and refuses any rule on it (plumbing#316). It runs on the whole
// tree, after rootObject, because a node without a type can still get one: the root always does, and
// an allOf member hands its rules to its parent.
func (t *transpiler) dropUntypedRules(root *apiextensionsv1.JSONSchemaProps, path string) {
	walkRuleTree(root, nil, path, func(n *apiextensionsv1.JSONSchemaProps, _ *field.Path, path string) {
		if n.Type != "" || n.XIntOrString {
			return
		}
		for _, r := range n.XValidations {
			t.warn(path, KindConstraintDropped, fmt.Sprintf(
				"x-kubernetes-validations rule %q is on a node without a type, where a CRD can't hold it; give the node a type -> dropped", r.Rule))
		}
		n.XValidations = nil
	})
}

func hasRule(rs []apiextensionsv1.ValidationRule, rule string) bool {
	for _, r := range rs {
		if r.Rule == rule {
			return true
		}
	}
	return false
}

// mergeAllOf is the structural merge; rules reports each contributor's x-kubernetes-validations
// (member -1 is the base node itself).
func (t *transpiler) mergeAllOf(node *schemas.Type, path string, stack map[string]bool, rules func(member int, r []apiextensionsv1.ValidationRule)) *apiextensionsv1.JSONSchemaProps {
	merged := &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{}}
	reqSet := map[string]bool{}
	// Whether any member requires an object. Without one the merge has no object structure to hold,
	// and forcing `type: object` would refuse the strings, numbers and lists the members accept
	// (plumbing#186), so the result is any value instead.
	sawObject := false
	// `required` of contributors that declare no properties of their own (plumbing#347): it holds for
	// the merged node when that is an object.
	var loose []string

	absorb := func(member int, n *schemas.Type) {
		if n == nil {
			return
		}
		// A member does not declare the properties its rules test; its parent's merge does (it holds
		// the base node's, and the earlier members'). resolveDefault reads the declaration there.
		if member >= 0 {
			prev, prevDepth := t.allOfDecl, t.allOfDepth
			t.allOfDecl, t.allOfDepth = merged, len(t.vp)
			defer func() { t.allOfDecl, t.allOfDepth = prev, prevDepth }()
		}
		sub := t.transpile(n, path, stack)
		if sub == nil {
			return
		}
		if len(sub.XValidations) > 0 {
			rules(member, sub.XValidations)
		}
		loose = append(loose, t.takeLooseRequired(sub)...)
		if lost := lostInMerge(sub); len(lost) > 0 {
			who := "the node"
			if member >= 0 {
				who = fmt.Sprintf("allOf/%d", member)
			}
			t.warn(path, KindConstraintDropped, fmt.Sprintf(
				"%s declares %s, which the merge of an allOf cannot carry -> dropped", who, strings.Join(lost, ", ")))
		}
		if sub.Type != "" && sub.Type != "object" {
			// non-object member in an allOf we can't structurally merge — widen.
			merged.XPreserveUnknownFields = boolPtr(true)
			return
		}
		if sub.Type == "object" {
			sawObject = true
		}
		for k, v := range sub.Properties {
			merged.Properties[k] = v
		}
		for _, r := range sub.Required {
			reqSet[r] = true
		}
		// A map's keys are not declared on the merge, so without this the apiserver would prune them.
		if (sub.XPreserveUnknownFields != nil && *sub.XPreserveUnknownFields) || sub.AdditionalProperties != nil {
			merged.XPreserveUnknownFields = boolPtr(true)
		}
		if merged.Description == "" && sub.Description != "" {
			merged.Description = sub.Description
		}
	}

	base := *node
	base.AllOf = nil
	absorb(-1, &base)
	for i, m := range node.AllOf {
		absorb(i, m)
	}

	if !sawObject && len(merged.Properties) == 0 && len(reqSet) == 0 {
		out := anyValue()
		out.Description = merged.Description
		if node.Description != "" {
			out.Description = node.Description
		}
		t.addLooseRequired(out, uniqueStrings(loose), path) // an allOf around this one may be an object
		return out
	}
	var open []string // not yet required, nor already found to be supplied by ValuesDefaults
	for _, r := range uniqueStrings(loose) {
		if !reqSet[r] && !slices.Contains(t.relaxedRequired[path], r) {
			open = append(open, r)
		}
	}
	for _, r := range t.structuralRequired(open, path) {
		reqSet[r] = true
	}
	if len(merged.Properties) == 0 {
		merged.Properties = nil
		if merged.XPreserveUnknownFields == nil {
			merged.XPreserveUnknownFields = boolPtr(true)
		}
	}
	if len(reqSet) > 0 {
		for r := range reqSet {
			merged.Required = append(merged.Required, r)
		}
		sort.Strings(merged.Required)
	}
	if node.Description != "" {
		merged.Description = node.Description
	}
	return merged
}

// attachUnion keeps a oneOf/anyOf ONLY if every member is constraint-only (no type/properties/items)
// — the structural-legal subset. A true union of divergent shapes is degraded: dropped + the node
// widened to preserve-unknown so no field is silently pruned. Returns true if the node became a
// (widened) object as a result of an all-degraded union with no base type.
func (t *transpiler) attachUnion(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type, path string, stack map[string]bool) bool {
	members := node.OneOf
	setter := func(v []apiextensionsv1.JSONSchemaProps) { out.OneOf = v }
	kind := "oneOf"
	if len(node.AnyOf) > 0 {
		members = node.AnyOf
		setter = func(v []apiextensionsv1.JSONSchemaProps) { out.AnyOf = v }
		kind = "anyOf"
	}

	constraintOnly := true
	for _, m := range members {
		if m == nil {
			continue
		}
		if len(m.Type) > 0 || len(m.Properties) > 0 || m.Items != nil || m.Ref != "" ||
			len(m.AllOf) > 0 || len(m.AnyOf) > 0 || len(m.OneOf) > 0 || m.AdditionalProperties != nil {
			constraintOnly = false
			break
		}
	}

	if constraintOnly {
		// Members are transpiled by the normal path, which stamps structure onto them — a member with
		// no usable type falls through to openObject() and gains `type: object` +
		// x-kubernetes-preserve-unknown-fields. Both are FORBIDDEN inside a junctor and make the
		// apiserver reject the entire CRD, so strip everything structural before emitting
		// (see junctor.go for the rule and the builder-publish incident it froze).
		var v []apiextensionsv1.JSONSchemaProps
		vacuous := false
		for _, m := range members {
			sub, dropped := junctorMemberSchema(m)
			t.warnDropped(path, dropped)
			if sub == nil {
				continue
			}
			sanitizeJunctorMember(sub) // belt-and-braces: nothing structural may survive here
			if isVacuousJunctorMember(*sub) {
				vacuous = true
			}
			v = append(v, *sub)
		}

		// A member that sanitizes to {} matches everything, which makes the whole union satisfied by
		// any value: emitting it would be a no-op wearing a constraint's clothes. Drop the union and
		// say so, rather than shipping a validation that silently never fails.
		if vacuous || len(v) < 2 {
			t.warn(path, KindConstraintDropped, kind+" carried no expressible constraints after removing structure forbidden inside a junctor -> union dropped")
			return false
		}

		setter(v)
		return false
	}

	// An int-or-string node is already as wide as it may be: the apiserver refuses
	// x-kubernetes-preserve-unknown-fields alongside x-kubernetes-int-or-string, so widening it
	// further made the WHOLE CRD invalid (the Kubernetes quantity maps of installer's schema, 63
	// structural errors). The union's member constraints are what is lost, so that is the report.
	if out.XIntOrString {
		t.warn(path, KindConstraintDropped, kind+" of divergent shapes on an int-or-string node -> union dropped")
		return false
	}
	t.warn(path, KindStructureLoosened, kind+" of divergent shapes -> degraded to preserve-unknown")
	if out.Type == "" {
		// Any value, not `type: object`: the members may be strings, numbers or lists, and an object
		// type would refuse every one of them (plumbing#186).
		out.XPreserveUnknownFields = boolPtr(true)
		return true
	}
	if out.Type == "object" {
		out.XPreserveUnknownFields = boolPtr(true)
	}
	return false
}

func (t *transpiler) copyEnum(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type, path string) {
	// `out.Type == ""` is the untyped case the apiserver would reject an enum on — EXCEPT for an
	// int-or-string node, which deliberately carries no `type` and does accept one. That arm was
	// unreachable until #77: an int-or-string node used to return from transpile before reaching
	// here, so admitting it now is not a relaxation of a decision, it is the first time the
	// decision has had to be made.
	if len(node.Enum) == 0 || out.Type == "object" {
		return
	}
	if out.Type == "" && !out.XIntOrString {
		return
	}
	dropped := 0
	for _, e := range node.Enum {
		raw, err := json.Marshal(e)
		if err != nil {
			dropped++
			continue
		}
		out.Enum = append(out.Enum, apiextensionsv1.JSON{Raw: raw})
	}
	// The kind depends on what is left. Some values carried: the dropped one is now REFUSED. None
	// carried: there is no enum at all, so anything is accepted.
	for i := 0; i < dropped; i++ {
		if len(out.Enum) == 0 {
			t.warn(path, KindConstraintDropped, "undmarshalable enum value dropped")
		} else {
			t.warn(path, KindAcceptanceNarrowed, "undmarshalable enum value dropped")
		}
	}
}

func (t *transpiler) copyDefault(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type, path string) {
	if node.Default == nil {
		return
	}
	raw, err := json.Marshal(node.Default)
	if err != nil {
		t.warn(path, KindDefaultDropped, "unmarshalable default dropped")
		return
	}
	out.Default = &apiextensionsv1.JSON{Raw: raw}
	if t.carried != nil {
		t.carried[out.Default] = node
	}
}

// It returns the reasons any bound could not be expressed, for the caller to warn at its own path:
// a keyword is never dropped silently (plumbing#110).
func copyScalarValidation(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type) (dropped []string) {
	out.Pattern = node.Pattern
	out.MultipleOf = node.MultipleOf
	var why string
	out.Minimum, out.ExclusiveMinimum, why = numericBound("exclusiveMinimum", node.Minimum, node.ExclusiveMinimum, false)
	if why != "" {
		dropped = append(dropped, why)
	}
	out.Maximum, out.ExclusiveMaximum, why = numericBound("exclusiveMaximum", node.Maximum, node.ExclusiveMaximum, true)
	if why != "" {
		dropped = append(dropped, why)
	}
	if node.MinLength > 0 {
		v := int64(node.MinLength)
		out.MinLength = &v
	}
	if node.MaxLength > 0 {
		v := int64(node.MaxLength)
		out.MaxLength = &v
	}
	return dropped
}

// numericBound folds a JSON Schema bound and its exclusive keyword into the CRD's form
// (plumbing#110). apiextensions v1 has draft 4's shape: minimum/maximum plus a BOOLEAN
// exclusiveMinimum/exclusiveMaximum that makes it strict. The keyword's meaning changed between
// drafts, which is why the model parses it as `any`:
//
//   - draft 4, a boolean: true makes the bound strict. It means nothing without the bound, so
//     true with no bound is reported, not emitted;
//   - draft 6+, a number N: a strict bound of its own, independent of minimum/maximum. Both apply,
//     so the tighter wins: for a lower bound, N when N >= minimum (x > N then implies x >= minimum),
//     else minimum, inclusive; mirrored for an upper bound. Equal values give the strict one;
//   - anything else is reported and dropped.
//
// Before this, both forms were parsed and never emitted: a draft-6 bound vanished, and a draft-4
// strict minimum became inclusive, admitting the bound itself.
func numericBound(keyword string, bound *float64, exclusive *any, upper bool) (*float64, bool, string) {
	if exclusive == nil || *exclusive == nil {
		return bound, false, ""
	}
	switch v := (*exclusive).(type) {
	case bool:
		if !v {
			return bound, false, ""
		}
		if bound == nil {
			return nil, false, fmt.Sprintf("%s: true without %s bounds nothing (draft 4) -> dropped", keyword, boundName(upper))
		}
		return bound, true, ""
	case float64:
		n := v
		if bound == nil || (!upper && n >= *bound) || (upper && n <= *bound) {
			return &n, true, ""
		}
		return bound, false, ""
	default:
		return bound, false, fmt.Sprintf("%s of type %T is neither a draft-4 boolean nor a draft-6 number -> dropped", keyword, v)
	}
}

func boundName(upper bool) string {
	if upper {
		return "maximum"
	}
	return "minimum"
}

// copyObjectValidation copies the object-size constraints. It exists because they were MISSING:
// schemas.Type parses maxProperties/minProperties (schemas/model.go) and nothing copied them to the
// CRD, so an author who bounded a map had the bound silently dropped.
//
// Two consequences, and the second is why this was found at all:
//
//   - the author's constraint was lost. maxProperties is permitted in a structural schema, so there
//     was never a reason not to emit it.
//   - a map ancestor was therefore ALWAYS unbounded to the apiserver's cost estimator, which
//     multiplies by the product of every enclosing array/map bound. A uniqueness rule anywhere
//     under a map was unbudgetable no matter what the author wrote, and the only advice we could
//     give them ("bound the enclosing map") did not work.
//
// Found by a surviving mutant: walkDropUnbudgetable's `node.MaxProperties != nil` term could never
// be true on a transpiled schema, so a mutant that deleted it changed nothing any test could see.
// The mutant was reachable in production and unreachable from the suite — the gap was the emitter,
// not the test.
func copyObjectValidation(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type) {
	if node.MinProperties > 0 {
		v := int64(node.MinProperties)
		out.MinProperties = &v
	}
	if node.MaxProperties > 0 {
		v := int64(node.MaxProperties)
		out.MaxProperties = &v
	}
}

func copyArrayValidation(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type) {
	if node.MinItems > 0 {
		v := int64(node.MinItems)
		out.MinItems = &v
	}
	if node.MaxItems > 0 {
		v := int64(node.MaxItems)
		out.MaxItems = &v
	}
	applyUniqueItems(out, node)
}

// applyUniqueItems translates a JSON-Schema `uniqueItems: true` into a form Kubernetes accepts.
// A CRD structural schema FORBIDS `uniqueItems: true` outright — the apiserver rejects it because
// the runtime complexity would be quadratic — so it cannot be passed through. We preserve the
// intent wherever it is cheaply expressible, matching the transpiler's "emit the k8s-idiomatic
// equivalent, else degrade with a warning" philosophy:
//
//   - scalar items         -> x-kubernetes-list-type: set. The native, apiserver-enforced
//     uniqueness for scalar lists (O(1) to declare, no cost budget) — the
//     idiomatic CRD replacement for uniqueItems.
//   - non-scalar + bounded -> a CEL x-kubernetes-validations uniqueness rule. Uniqueness is
//     inherently O(n^2) in CEL, so this is only emitted when maxItems bounds
//     the array — otherwise the CEL cost estimator would reject the rule (the
//     same quadratic-cost concern the uniqueItems ban exists for).
//   - otherwise            -> dropped. A working CRD that just does not enforce uniqueness on this
//     field beats one the apiserver refuses to register.
//
// `uniqueItems: false`/unset leaves out.UniqueItems at its false zero value. An explicitly-authored
// x-kubernetes-list-type is respected (uniqueItems is then redundant or the author's concern).
func applyUniqueItems(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type) {
	if !node.UniqueItems {
		return
	}
	if node.XListType != nil {
		return
	}
	if isScalarItems(out) {
		setType := "set"
		out.XListType = &setType
		return
	}
	if out.MaxItems != nil {
		out.XValidations = append(out.XValidations, apiextensionsv1.ValidationRule{
			Rule:    "self.all(x, self.exists_one(y, y == x))",
			Message: "Items must be unique",
		})
	}
}

// isScalarItems reports whether an array's items are a single scalar type
// (string/integer/number/boolean), for which x-kubernetes-list-type: set is valid.
func isScalarItems(out *apiextensionsv1.JSONSchemaProps) bool {
	if out.Items == nil || out.Items.Schema == nil {
		return false
	}
	switch out.Items.Schema.Type {
	case "string", "integer", "number", "boolean":
		return true
	default:
		return false
	}
}

// primaryType returns the single structural type and whether the node is nullable
// (type given as ["T","null"]).
// isIntOrStringUnion reports whether the non-null members are EXACTLY integer and string.
//
// Narrow on purpose. `x-kubernetes-int-or-string` means precisely "an integer or a string", so it
// is the structural spelling of that one union and of no other. A looser test — "contains string"
// or "any two scalars" — would claim a node accepts things it does not, which is worse than the
// narrowing it would replace: a wrong ACCEPT admits an object the renderer then cannot read, with
// no error anywhere, while a wrong reject is at least loud.
func isIntOrStringUnion(tl schemas.TypeList) bool {
	seen := map[string]bool{}
	for _, t := range tl {
		if t == schemas.TypeNameNull {
			continue
		}
		seen[t] = true
	}
	return len(seen) == 2 && seen[schemas.TypeNameInteger] && seen[schemas.TypeNameString]
}

// isIntOrStringJunction reports whether node's only junction is an anyOf or oneOf of exactly two
// bare members, {type: integer} and {type: string}: JSON Schema's spelling of int-or-string, the
// same claim as type: ["integer","string"] (isIntOrStringUnion) and as the x-kubernetes extension.
// It is how Kubernetes' own quantity fields are written (resources.limits/requests), usually WITH
// x-kubernetes-int-or-string: true beside it. As a "union of divergent shapes" it was widened to
// preserve-unknown: with the extension that is a structural error that fails the whole CRD, and
// without it the field silently accepted any value.
//
// Bare means a member carries a single type and nothing else but annotations: a member with a
// constraint of its own (a pattern, a bound) is left to attachUnion, which reports what it drops.
// Narrow on purpose, as isIntOrStringUnion: number|string is not int-or-string.
func isIntOrStringJunction(node *schemas.Type) bool {
	if (len(node.AnyOf) > 0) == (len(node.OneOf) > 0) || len(node.AllOf) > 0 {
		return false
	}
	members := node.AnyOf
	if len(members) == 0 {
		members = node.OneOf
	}
	if len(members) != 2 {
		return false
	}
	seen := map[string]bool{}
	for _, m := range members {
		if m == nil || len(m.Type) != 1 {
			return false
		}
		bare := *m
		bare.Type, bare.Description, bare.Title = nil, "", ""
		if !reflect.DeepEqual(bare, schemas.Type{}) {
			return false
		}
		seen[m.Type[0]] = true
	}
	return seen[schemas.TypeNameInteger] && seen[schemas.TypeNameString]
}

// droppedUnionMembers returns the non-null members primaryType discards: everything after the
// first. Used only to say so — the behaviour is unchanged.
func droppedUnionMembers(tl schemas.TypeList) []string {
	var kept bool
	var dropped []string
	for _, t := range tl {
		if t == schemas.TypeNameNull {
			continue
		}
		if !kept {
			kept = true
			continue
		}
		dropped = append(dropped, t)
	}
	return dropped
}

func primaryType(tl schemas.TypeList) (string, bool) {
	if len(tl) == 0 {
		return "", false
	}
	nullable := false
	primary := ""
	for _, t := range tl {
		if t == schemas.TypeNameNull {
			nullable = true
			continue
		}
		if primary == "" {
			primary = t
		}
	}
	return primary, nullable
}

func openObject() *apiextensionsv1.JSONSchemaProps {
	return &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: boolPtr(true)}
}

// anyValue is JSON Schema's `{}`: a node that declares no type accepts ANY value: string, number,
// boolean, list or object. A structural schema may omit `type` on exactly such a node, provided it
// carries x-kubernetes-preserve-unknown-fields. openObject() is NOT a substitute: its `type: object`
// makes the apiserver refuse every non-object value ("must be of type object"), which is what an
// untyped node and an array without `items` used to get (plumbing#186: trust-manager's
// `targetNamespaces: {type: array, items: {}}` refused a list of namespace names).
func anyValue() *apiextensionsv1.JSONSchemaProps {
	return &apiextensionsv1.JSONSchemaProps{XPreserveUnknownFields: boolPtr(true)}
}

// untyped is the node for a schema with no usable type: any value is accepted
// (anyValue), but what describes the node and the default its author wrote
// are kept (core-provider#613). A values schema infers a decimal leaf untyped
// on purpose ({default: 0.5}), and the default used to vanish here with no
// warning, along with the description, title and example. An enum can't be
// kept, since the apiserver refuses one on an untyped node, so it is dropped
// with a ConstraintDropped warning. The rules stay on the node until
// dropUntypedRules, which knows whether it got a type after all.
func (t *transpiler) untyped(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type, path string) *apiextensionsv1.JSONSchemaProps {
	av := anyValue()
	av.Description = out.Description
	av.Title = node.Title
	t.copyDefault(av, node, path)
	t.copyExample(av, node, path)
	for _, r := range node.XValidations {
		av.XValidations = append(av.XValidations, toValidationRule(r))
	}
	// Only an enum whose first value is null gets here (inferType types a node from its enum's first
	// value and from any non-null const), and `const: null`, which a CRD can't hold on an untyped
	// node: a CEL rule can't reference it, and null isn't stored there (plumbing#227).
	if len(node.Enum) > 0 {
		t.warn(path, KindConstraintDropped, "enum without a typed node -> any value (constraint dropped)")
	}
	if node.ConstNull {
		t.warn(path, KindConstraintDropped, "const: null without a typed node -> any value (constraint dropped)")
	}
	if kws := untypedConstraints(out, node); len(kws) > 0 {
		t.warn(path, KindConstraintDropped, strings.Join(kws, ", ")+" without a typed node -> any value (constraint dropped)")
	}
	t.addLooseRequired(av, node.Required, path)
	return av
}

// untypedConstraints names the value validations of a node without a type (plumbing#344). JSON Schema
// applies each only to values of its own type, so no type can be inferred from them: minLength on such
// a node still accepts a number. out holds the union attachUnion kept, if any.
func untypedConstraints(out *apiextensionsv1.JSONSchemaProps, node *schemas.Type) []string {
	var kws []string
	for _, k := range []struct {
		name string
		set  bool
	}{
		{"format", node.Format != ""},
		{"minimum", node.Minimum != nil},
		{"exclusiveMinimum", node.ExclusiveMinimum != nil},
		{"maximum", node.Maximum != nil},
		{"exclusiveMaximum", node.ExclusiveMaximum != nil},
		{"multipleOf", node.MultipleOf != nil},
		{"minLength", node.MinLength > 0},
		{"maxLength", node.MaxLength > 0},
		{"pattern", node.Pattern != ""},
		{"minItems", node.MinItems > 0},
		{"maxItems", node.MaxItems > 0},
		{"uniqueItems", node.UniqueItems},
		{"minProperties", node.MinProperties > 0},
		{"maxProperties", node.MaxProperties > 0},
		{"anyOf", len(out.AnyOf) > 0},
		{"oneOf", len(out.OneOf) > 0},
	} {
		if k.set {
			kws = append(kws, k.name)
		}
	}
	return kws
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// rootObject keeps the spec and status roots objects. A Helm values root is always a map, so an
// untyped root narrows nothing by becoming an open object, and parent defaults, conditions and
// observedGeneration build on that shape. Explicit here because an allOf with no object member, or
// a divergent union, now comes out as anyValue() and may sit at the root.
func rootObject(p *apiextensionsv1.JSONSchemaProps) *apiextensionsv1.JSONSchemaProps {
	if p == nil {
		return openObject()
	}
	if p.Type == "" && !p.XIntOrString {
		p.Type = "object"
		p.XPreserveUnknownFields = boolPtr(true)
	}
	return p
}

func boolPtr(b bool) *bool { return &b }

// mergeConditionedStatus injects the crossplane commonv1.ConditionedStatus shape into a managed
// resource's status (matching what the Go-struct path inlined via commonv1.ConditionedStatus), plus
// `observedGeneration`, and returns any warning about the latter.
//
// OBSERVEDGENERATION (#82). It is the Kubernetes convention for "has the controller caught up with my
// spec change?", the same class of synthetic convention field as `conditions`, and nothing declared
// it. A controller writing it therefore had every write PRUNED by the apiserver: measured on
// oasgen-generated kinds, baremetalnodes 0/6, nodepowers 0/6, ports 0/12. It is injected
// TYPE-AWARE, because a status schema can be built from author-controlled names (an OpenAPI response
// field may literally be called observedGeneration):
//
//	absent                   inject {type: integer, format: int64}
//	present, type integer    leave it (core-provider declares it itself; no CRD change for it)
//	present, no type         REPLACE it with {type: integer, format: int64} and warn
//	                         KindConventionReplaced (plumbing#298)
//	present, any other type  REFUSE with *ConventionConflictError: every Krateo controller writes an
//	                         int64 generation there, so the CRD would install and then reject every
//	                         status write (plumbing#298; was keep-and-warn, #82)
//
// Matching is case-sensitive: only the exact key `observedGeneration` under status is affected.
func mergeConditionedStatus(status *apiextensionsv1.JSONSchemaProps) ([]Warning, error) {
	if status.Type != "object" {
		return nil, nil
	}
	if status.Properties == nil {
		status.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
	}
	var warnings []Warning
	conventionOG := apiextensionsv1.JSONSchemaProps{
		Type: "integer", Format: "int64",
		Description: "ObservedGeneration is the metadata.generation the controller last reconciled.",
	}
	if og, declared := status.Properties["observedGeneration"]; !declared {
		status.Properties["observedGeneration"] = conventionOG
	} else if og.Type == "" {
		status.Properties["observedGeneration"] = conventionOG
		warnings = append(warnings, Warning{Path: "status.observedGeneration", Kind: KindConventionReplaced,
			Message: "the status schema declares it without a type; the untyped declaration was replaced " +
				"by the convention {type: integer, format: int64}"})
	} else if og.Type != "integer" {
		return warnings, &ConventionConflictError{Path: "status.observedGeneration", Type: og.Type}
	}
	// Allocated per call, so no two generated CRDs share the Minimum pointer.
	minOG := 0.0
	status.Properties["conditions"] = apiextensionsv1.JSONSchemaProps{
		Type:        "array",
		Description: "Conditions of the resource.",
		Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{
			Type:     "object",
			Required: []string{"lastTransitionTime", "reason", "status", "type"},
			Properties: map[string]apiextensionsv1.JSONSchemaProps{
				"lastTransitionTime": {Type: "string", Format: "date-time",
					Description: "LastTransitionTime is the last time this condition transitioned from one status to another."},
				"message": {Type: "string",
					Description: "A Message containing details about this condition's last transition from one status to another, if any."},
				"observedGeneration": {Type: "integer", Format: "int64", Minimum: &minOG,
					Description: "ObservedGeneration is the .metadata.generation that the condition was set based upon."},
				"reason": {Type: "string", Description: "A Reason for this condition's last transition from one status to another."},
				"status": {Type: "string", Description: "Status of this condition; is it currently True, False, or Unknown?"},
				"type":   {Type: "string", Description: "Type of this condition. At most one of each condition type may apply to a resource at any point in time."},
			},
		}},
	}
	return warnings, nil
}

// assembleCRD builds the CustomResourceDefinition envelope directly from Options (never from Go
// structs / controller-gen markers).
func (t *transpiler) assembleCRD(opts Options, specProps, statusProps *apiextensionsv1.JSONSchemaProps) *apiextensionsv1.CustomResourceDefinition {
	plural := strings.ToLower(flect.Pluralize(opts.Kind))
	singular := strings.ToLower(opts.Kind)
	versionName := NormalizeVersionName(opts.Version)

	root := apiextensionsv1.JSONSchemaProps{
		Type: "object",
		Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"apiVersion": {Type: "string", Description: apiVersionDesc},
			"kind":       {Type: "string", Description: kindDesc},
			"metadata":   {Type: "object"},
			"spec":       *specProps,
			"status":     *statusProps,
		},
	}

	return &apiextensionsv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + opts.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: opts.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural:     plural,
				Singular:   singular,
				Kind:       opts.Kind,
				ListKind:   opts.Kind + "List",
				Categories: opts.Categories,
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    versionName,
				Served:  true,
				Storage: true,
				AdditionalPrinterColumns: []apiextensionsv1.CustomResourceColumnDefinition{{
					Name:     "AGE",
					Type:     "date",
					JSONPath: ".metadata.creationTimestamp",
				}},
				Schema:       &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &root},
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
			}},
		},
	}
}

// validateCRD runs the generated CRD through the API server's OWN admission validation
// (ValidateCustomResourceDefinition), converting v1 -> internal first. A non-empty error list
// means the apiserver would reject the CRD, and generation fails with it. It does not say whose fault
// that is: checkDefaults has already ruled out the input's own contradictory defaults, and
// refusalAttribution says so (plumbing#36).
func validateCRD(v1crd *apiextensionsv1.CustomResourceDefinition, target celTarget) error {
	errs, err := crdErrors(v1crd, target)
	if err != nil {
		return err
	}
	return joinCRDErrors(errs)
}

func joinCRDErrors(errs field.ErrorList) error {
	if len(errs) > 0 {
		msgs := make([]string, 0, len(errs))
		for _, e := range errs {
			msgs = append(msgs, e.Error())
		}
		return fmt.Errorf("%d structural error(s): %s", len(errs), strings.Join(msgs, "; "))
	}
	return nil
}

// crdErrors is the apiserver's own validation of the CRD plus the target-version CEL check, as the
// structured errors validateCRD joins into one.
func crdErrors(v1crd *apiextensionsv1.CustomResourceDefinition, target celTarget) (field.ErrorList, error) {
	scheme := runtime.NewScheme()
	apiextinstall.Install(scheme)

	var internal apiextensions.CustomResourceDefinition
	if err := scheme.Convert(v1crd, &internal, nil); err != nil {
		return nil, fmt.Errorf("v1 -> internal conversion: %w", err)
	}
	// Mirror what the apiserver's CRD create strategy does in PrepareForCreate: seed
	// status.storedVersions with the storage version before validating (otherwise
	// ValidateCustomResourceDefinitionStatus rejects the empty storedVersions). The emitted
	// YAML stays clean — this is only for the validation copy.
	for _, v := range internal.Spec.Versions {
		if v.Storage {
			internal.Status.StoredVersions = []string{v.Name}
		}
	}
	errs := validation.ValidateCustomResourceDefinition(context.TODO(), &internal)
	if len(errs) == 0 {
		// The apiserver's own gate compiles CEL at the LINKED libraries' version; this compiles it at
		// the target's (plumbing#70).
		if internal.Spec.Validation != nil {
			errs = celFloorErrors(internal.Spec.Validation.OpenAPIV3Schema, field.NewPath("spec", "validation", "openAPIV3Schema"), target)
		}
		for i, v := range internal.Spec.Versions {
			if v.Schema != nil {
				errs = append(errs, celFloorErrors(v.Schema.OpenAPIV3Schema, field.NewPath("spec", "versions").Index(i).Child("schema", "openAPIV3Schema"), target)...)
			}
		}
	}
	return errs, nil
}

// uniquenessRule is the exact rule applyUniqueItems emits. Matched on BOTH the rule text and the
// message so the pass below can only ever remove OUR rule — an author's own
// x-kubernetes-validations entry is not ours to drop, and silently deleting a hand-written
// constraint would be a far worse defect than the one this fixes.
const (
	uniquenessRule    = "self.all(x, self.exists_one(y, y == x))"
	uniquenessMessage = "Items must be unique"
)

// dropUnbudgetableUniquenessRules removes the generated uniqueness rule from any array whose
// ANCESTORS are not all bounded, and reports how many it removed.
//
// # The defect this fixes (reported by the oasgen-provider session)
//
// applyUniqueItems emits an O(n^2) CEL uniqueness rule gated on the array's OWN maxItems. The
// apiserver's cost estimator does not price a rule by its own array's bound: it multiplies by the
// product of EVERY enclosing array/map bound, and an unbounded ancestor falls back to a cardinality
// of up to ~10^6 (MaxRequestSizeBytes / (minSerializedSize + 1)). So the rule is refused however
// tightly the array itself is bounded.
//
// Measured through the real generator, with the ancestor-bounded arm as the control:
//
//	own maxItems 2  under an UNBOUNDED ancestor  -> refused,  3.1x over the per-rule budget
//	own maxItems 4  under an UNBOUNDED ancestor  -> refused,  9.4x
//	own maxItems 8  under an UNBOUNDED ancestor  -> refused, 32.1x
//	own maxItems 8  under a BOUNDED ancestor     -> GENERATED OK   <- isolates the ancestor
//	own maxItems 32 at the top level             -> GENERATED OK
//
// And because validateCRD runs the apiserver's own gate before emitting, the symptom is not a chart
// that fails to install — it is a CRD that never generates, surfacing as a composition that never
// converges.
//
// # Why a post-pass rather than a check at the emitting site
//
// applyUniqueItems receives only the local node: copyArrayValidation passes (out, node) and nothing
// in the recursive transpiler threads a path or an ancestor stack. Threading one would touch every
// converter for one caller's benefit.
//
// The deeper reason is that the constraint is a property of the WHOLE PATH, so it belongs in a pass
// that can see the path. The finished schema has every bound; the emitting site has exactly one.
//
// # Dropping is already the documented fallback
//
// applyUniqueItems drops the rule when maxItems is absent, for the same cost reason, and says so:
// "A working CRD that just does not enforce uniqueness on this field beats one the apiserver
// refuses to register." This extends that judgement to the case it got wrong. Losing a constraint
// is the smaller loss; the alternative is losing the entire CRD.
func dropUnbudgetableUniquenessRules(crd *apiextensionsv1.CustomResourceDefinition) int {
	if crd == nil {
		return 0
	}
	dropped := 0
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		// The root itself is an object and is not a cardinality multiplier, so ancestors start
		// bounded.
		dropped += walkDropUnbudgetable(v.Schema.OpenAPIV3Schema, true)
	}
	return dropped
}

// walkDropUnbudgetable descends a schema carrying whether every enclosing array/map is bounded.
func walkDropUnbudgetable(node *apiextensionsv1.JSONSchemaProps, ancestorsBounded bool) int {
	if node == nil {
		return 0
	}
	dropped := 0

	// Remove OUR uniqueness rule when an enclosing array/map is unbounded. The array's own bound is
	// already required by applyUniqueItems; this is about everything above it.
	if !ancestorsBounded && len(node.XValidations) > 0 {
		kept := make([]apiextensionsv1.ValidationRule, 0, len(node.XValidations))
		for _, r := range node.XValidations {
			if r.Rule == uniquenessRule && r.Message == uniquenessMessage {
				dropped++
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			// Leave the field nil rather than an empty slice: the apiserver's cost estimate is
			// gated on len(XValidations) > 0, and an empty-but-present slice is a difference the
			// emitted YAML would show for no reason.
			node.XValidations = nil
		} else {
			node.XValidations = kept
		}
	}

	// An ARRAY multiplies by its maxItems; unbounded, it multiplies by the estimator's fallback.
	//
	// Both item forms are walked. A structural CRD schema forbids the tuple form (JSONSchemas), so
	// this transpiler never emits one — but walking it costs two lines and the alternative is a
	// silent miss if that ever changes.
	if node.Items != nil {
		if node.Items.Schema != nil {
			dropped += walkDropUnbudgetable(node.Items.Schema, ancestorsBounded && node.MaxItems != nil)
		}
		for i := range node.Items.JSONSchemas {
			dropped += walkDropUnbudgetable(&node.Items.JSONSchemas[i], ancestorsBounded && node.MaxItems != nil)
		}
	}

	// A MAP (additionalProperties with a schema) multiplies by its maxProperties.
	if node.AdditionalProperties != nil && node.AdditionalProperties.Schema != nil {
		dropped += walkDropUnbudgetable(node.AdditionalProperties.Schema,
			ancestorsBounded && node.MaxProperties != nil)
	}

	// Named properties of an object are NOT a multiplier — each is a distinct field, so the
	// ancestor-bounded state passes through unchanged.
	for name := range node.Properties {
		p := node.Properties[name]
		dropped += walkDropUnbudgetable(&p, ancestorsBounded)
		node.Properties[name] = p
	}
	return dropped
}

// validateDroppingHoisted is validateCRD, except that a refusal of a rule that was HOISTED from an
// allOf member drops that rule with a ConstraintDropped naming the path, the rule and the refusal,
// then validates again (plumbing#312). The author never wrote a hoisted rule at its position, and
// the apiserver prices a rule by every enclosing array/map bound, so a rule that is affordable on the
// member can be over budget on the parent. Refusals of authored rules, and of anything else, fail
// generation as before.
//
// Each pass drops the hoisted rules with a PER-RULE refusal, all at once. Only when none is left and
// the schema-wide total is still refused does it drop ONE contributor (a nested rule before any other,
// then the first in field-path order) and validate again: the total is refused because of the costly rules, and a cheap hoisted
// rule that merely contributes to it is carried once they are gone.
func (t *transpiler) validateDroppingHoisted(crd *apiextensionsv1.CustomResourceDefinition, target celTarget) error {
	type cand struct {
		key, rule, inputPath, body string
		total, nested              bool
		base                       *field.Path
		top                        string
	}
	for {
		errs, err := crdErrors(crd, target)
		if err != nil {
			return err
		}
		if len(errs) == 0 {
			return nil
		}
		var perRule, total []cand
		seen := map[string]bool{}
		for i := range crd.Spec.Versions {
			v := &crd.Spec.Versions[i]
			if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
				continue
			}
			root := v.Schema.OpenAPIV3Schema
			// The internal conversion moves identical per-version schemas to spec.validation.
			for _, base := range []*field.Path{
				field.NewPath("spec", "versions").Index(i).Child("schema", "openAPIV3Schema"),
				field.NewPath("spec", "validation", "openAPIV3Schema"),
			} {
				for _, top := range []string{"spec", "status"} {
					p, ok := root.Properties[top]
					if !ok {
						continue
					}
					sites := map[string]ruleSite{}
					collectRuleSites(&p, base.Child("properties").Key(top), top, sites)
					for _, e := range errs {
						// The apiserver checks a default literal against the rules before it fills in
						// anything beneath it. A nested rule that refuses the CRD's own default goes.
						if node, ok := refusedDefault(e.Field); ok {
							for _, key := range sortedSites(sites) { // warnings come in a fixed order
								s := sites[key]
								if strings.HasPrefix(key, node+".") && t.nested[hoistKey{s.inputPath, s.rule}] && !seen[key] {
									seen[key] = true
									perRule = append(perRule, cand{key: key, rule: s.rule, inputPath: s.inputPath, body: e.ErrorBody(), nested: true, base: base, top: top})
								}
							}
							continue
						}
						key, ok := ruleKey(e.Field)
						if !ok || seen[key] {
							continue
						}
						s, ok := sites[key]
						if !ok {
							continue
						}
						hk := hoistKey{s.inputPath, s.rule}
						// A hoisted rule is dropped on any refusal (plumbing#312). A rule rewritten against
						// ValuesDefaults only on a BUDGET refusal (cost or length): the ternary is the one thing it adds, and a
						// compile error in it is a generator bug that must fail generation, not loosen the CRD.
						// A nested rule is dropped on any refusal: the CRD is then as it was without it.
						if !(t.hoisted[hk] || t.nested[hk] || (t.substituted[hk] && isBudgetRefusal(e))) {
							continue
						}
						seen[key] = true
						c := cand{key, s.rule, s.inputPath, e.ErrorBody(), isTotalCostRefusal(e), t.nested[hk], base, top}
						if c.total {
							total = append(total, c)
						} else {
							perRule = append(perRule, c)
						}
					}
				}
			}
		}
		chosen := perRule
		if len(chosen) == 0 && len(total) > 0 {
			sort.Slice(total, func(i, j int) bool {
				if total[i].nested != total[j].nested {
					return total[i].nested
				}
				return total[i].key < total[j].key
			})
			chosen = total[:1]
		}
		if len(chosen) == 0 {
			return joinCRDErrors(errs)
		}
		drop := map[string]bool{}
		for _, c := range chosen {
			drop[c.key] = true
			if c.nested {
				t.warn(c.inputPath, KindConstraintDropped, fmt.Sprintf(
					"generated rule %q, about the inside of an object, is refused by the apiserver: %s -> dropped", c.rule, c.body))
				continue
			}
			if t.substituted[hoistKey{c.inputPath, c.rule}] {
				t.warn(c.inputPath, KindConstraintDropped, fmt.Sprintf(
					"generated rule %q, rewritten against ValuesDefaults, is refused at its position by the apiserver: %s -> dropped",
					c.rule, c.body))
				continue
			}
			t.warn(c.inputPath, KindConstraintDropped, fmt.Sprintf(
				"x-kubernetes-validations rule %q hoisted from allOf is refused at its position by the apiserver: %s -> dropped",
				c.rule, c.body))
		}
		for i := range crd.Spec.Versions {
			v := &crd.Spec.Versions[i]
			if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
				continue
			}
			root := v.Schema.OpenAPIV3Schema
			for _, base := range []*field.Path{
				field.NewPath("spec", "versions").Index(i).Child("schema", "openAPIV3Schema"),
				field.NewPath("spec", "validation", "openAPIV3Schema"),
			} {
				for _, top := range []string{"spec", "status"} {
					if p, ok := root.Properties[top]; ok {
						dropRuleSites(&p, base.Child("properties").Key(top), drop)
						root.Properties[top] = p
					}
				}
			}
		}
	}
}

// isTotalCostRefusal reports the apiserver's refusal that a rule contributed to the schema-wide cost
// total, as opposed to its own cost. The apiserver emits both as field.Forbidden with no code or
// constant to tell them apart, so this matches the stable stem of its message; a test pins it.
// The apiserver's budget refusals, by message stem (pinned by tests): a rule's estimated cost, the
// schema-wide total, and the length of the expression. The ternary a ValuesDefaults read adds can push
// a rule over any of them; a compile error is none of them.
const (
	costRefusalStem = "estimated rule cost exceeds budget"
	sizeRefusalStem = "expression code point size exceeds limit"
)

// isBudgetRefusal reports a refusal because a rule is too costly or too long, as opposed to wrong.
func isBudgetRefusal(e *field.Error) bool {
	return isTotalCostRefusal(e) || strings.Contains(e.Detail, costRefusalStem) || strings.Contains(e.Detail, sizeRefusalStem)
}

func isTotalCostRefusal(e *field.Error) bool {
	return strings.Contains(e.Detail, "contributed to estimated rule cost total")
}

type ruleSite struct {
	rule      string
	inputPath string
}

func sortedSites(sites map[string]ruleSite) []string {
	keys := make([]string, 0, len(sites))
	for k := range sites {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ruleKey cuts an apiserver error path down to "...x-kubernetes-validations[i]".
func ruleKey(p string) (string, bool) {
	const marker = "x-kubernetes-validations["
	i := strings.Index(p, marker)
	if i < 0 {
		return "", false
	}
	j := strings.Index(p[i:], "]")
	if j < 0 {
		return "", false
	}
	return p[:i+j+1], true
}

// walkRuleTree visits n and its children with the apiserver field path and the transpiler's input
// path of each (properties ".k", items "[]", additionalProperties "{}"), children written back.
func walkRuleTree(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, ip string, visit func(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, ip string)) {
	visit(n, fp, ip)
	names := make([]string, 0, len(n.Properties))
	for name := range n.Properties {
		names = append(names, name)
	}
	sort.Strings(names) // visit may warn, and warnings come in a fixed order
	for _, name := range names {
		c := n.Properties[name]
		walkRuleTree(&c, fp.Child("properties").Key(name), ip+"."+name, visit)
		n.Properties[name] = c
	}
	if n.Items != nil && n.Items.Schema != nil {
		walkRuleTree(n.Items.Schema, fp.Child("items"), ip+"[]", visit)
	}
	if n.AdditionalProperties != nil && n.AdditionalProperties.Schema != nil {
		walkRuleTree(n.AdditionalProperties.Schema, fp.Child("additionalProperties"), ip+"{}", visit)
	}
}

// collectRuleSites indexes every rule of the subtree by its apiserver field path.
func collectRuleSites(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, ip string, out map[string]ruleSite) {
	walkRuleTree(n, fp, ip, func(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, ip string) {
		for i, r := range n.XValidations {
			out[fp.Child("x-kubernetes-validations").Index(i).String()] = ruleSite{r.Rule, ip}
		}
	})
}

// dropRuleSites removes the rules whose field paths are in drop.
func dropRuleSites(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, drop map[string]bool) {
	walkRuleTree(n, fp, "", func(n *apiextensionsv1.JSONSchemaProps, fp *field.Path, _ string) {
		if len(n.XValidations) == 0 {
			return
		}
		kept := make([]apiextensionsv1.ValidationRule, 0, len(n.XValidations))
		for i, r := range n.XValidations {
			if !drop[fp.Child("x-kubernetes-validations").Index(i).String()] {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			kept = nil
		}
		n.XValidations = kept
	})
}
