package crdgen

import (
	"sort"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// materializeDefaultedParents makes nested defaults reachable when their parent object is omitted.
//
// Kubernetes applies a `default` only to a field whose PARENT exists in the submitted object. So a
// values schema shaped like this:
//
//	spec:
//	  image:            # optional object
//	    tag: "latest"   # has a default
//
// produces a CRD where creating a composition WITHOUT `spec.image` leaves `spec.image.tag` absent
// rather than defaulted. The author has to spell out `image: {}` to get a default they already
// declared, and nothing explains why. The fix is to give the optional parent `default: {}` so the
// apiserver materializes it and then applies the nested defaults — no mutating webhook
// (krateo-platformops/core-provider#138, originally #235).
//
// Two conditions, both necessary:
//
//   - The subtree must actually contain a default. Stamping `default: {}` on every optional object
//     would materialize empty objects nobody asked for, turning an absent field into a present-but-
//     empty one and changing what `has(spec.image)` means for anything reading the object.
//
//   - Materializing must be SAFE. If the object has a required property that would still be missing
//     after materialization, `default: {}` creates an object that fails its own validation — so the
//     apiserver would reject a composition that was previously valid by omission. Those parents are
//     left alone: a nested default is a convenience, and it must never cost validity.
//
// It RETURNS every field path it stamped, in generated-CRD form (`spec.image`, `spec.list[*].opts`),
// sorted. The stamp changes what the apiserver stores for an omitted field, and once a defaulted
// value is persisted it cannot be told apart from an authored one (plumbing#84), so a caller needs a
// census of where it happened rather than having to re-screen every schema by hand.
//
// `relaxed` is every key Options.ValuesDefaults dropped from a node's structural `required`, by the
// node's TRANSPILER path (items are "[]", where the reported path says "[*]"). Eligibility is decided
// on the AUTHORED required set, the schema's own plus these: a values-driven generation may relax
// `required`, but it must never ADD a default, and dropping a key would otherwise make a parent
// "safe" that is not safe without the values. nil means ValuesDefaults was not given.
func materializeDefaultedParents(schema *apiextensionsv1.JSONSchemaProps, path string, relaxed map[string][]string) []string {
	stamped := materializeAt(schema, path, path, relaxed)
	sort.Strings(stamped)
	return stamped
}

// authoredRequired is the node's required set as the schema author wrote it: what is left in
// schema.Required plus what ValuesDefaults dropped at rpath.
func authoredRequired(schema *apiextensionsv1.JSONSchemaProps, rpath string, relaxed map[string][]string) map[string]bool {
	required := map[string]bool{}
	for _, r := range schema.Required {
		required[r] = true
	}
	for _, r := range relaxed[rpath] {
		required[r] = true
	}
	return required
}

// materializeAt: path is the reported (generated-CRD) path, rpath the same node's transpiler path.
func materializeAt(schema *apiextensionsv1.JSONSchemaProps, path, rpath string, relaxed map[string][]string) []string {
	if schema == nil {
		return nil
	}
	var stamped []string

	// Depth-first: an inner parent must have its own default decided before an outer one asks
	// whether materializing it would satisfy an outer required property.
	for name := range schema.Properties {
		prop := schema.Properties[name]
		stamped = append(stamped, materializeAt(&prop, path+"."+name, rpath+"."+name, relaxed)...)
		schema.Properties[name] = prop
	}
	if schema.Items != nil && schema.Items.Schema != nil {
		stamped = append(stamped, materializeAt(schema.Items.Schema, path+"[*]", rpath+"[]", relaxed)...)
	}

	required := authoredRequired(schema, rpath, relaxed)

	for name := range schema.Properties {
		prop := schema.Properties[name]
		if required[name] {
			// A required parent is always present, so its children's defaults already apply.
			continue
		}
		if prop.Type != "object" || prop.Default != nil {
			continue
		}
		if !hasDefaultedDescendant(&prop, rpath+"."+name, relaxed) || !safeToMaterialize(&prop, rpath+"."+name, relaxed) {
			continue
		}
		prop.Default = &apiextensionsv1.JSON{Raw: []byte("{}")}
		schema.Properties[name] = prop
		stamped = append(stamped, path+"."+name)
	}
	return stamped
}

// hasDefaultedDescendant reports whether anything inside this object would actually be defaulted if
// the object came into existence — REACHABLY so. Without this check, materializing is pure noise.
//
// Reachability is the subtle half. A default two levels down only applies if the intermediate object
// also comes into existence, which happens when it is required by its parent or carries a default of
// its own. Descending blindly makes a parent look worth materializing because of a default that can
// never be reached, which is how builder-publish's `repository` got `default: {}` for the sake of a
// `name` default sealed behind a configurationRef we correctly refused to materialize (#142).
//
// The depth-first walk in materializeDefaultedParents is what makes this cheap: by the time a parent
// is evaluated, every child object has already had its own default decided, so `prop.Default != nil`
// is an accurate answer to "will this exist".
//
// It reads the AUTHORED required set like the other two checks. Today that is inert (it is only
// decisive for a node safeToMaterialize also accepts, which has no required key and so never
// descends), but one rule everywhere keeps the invariant structural rather than a coincidence.
func hasDefaultedDescendant(schema *apiextensionsv1.JSONSchemaProps, rpath string, relaxed map[string][]string) bool {
	required := authoredRequired(schema, rpath, relaxed)

	for name := range schema.Properties {
		prop := schema.Properties[name]
		if prop.Default != nil {
			return true
		}
		if prop.Type != "object" {
			continue
		}
		// Only descend where the child will actually exist once this object does.
		if !required[name] {
			continue
		}
		if hasDefaultedDescendant(&prop, rpath+"."+name, relaxed) {
			return true
		}
	}
	return false
}

// safeToMaterialize reports whether `default: {}` on this object is accepted by the apiserver.
//
// An object with ANY required property cannot be defaulted to `{}`. The apiserver validates a
// default value LITERALLY against its own schema and does not apply nested defaults to it first, so
// `{}` fails `required` even when every required property carries a default of its own.
//
// That distinction is the whole of krateo-platformops/core-provider#142. The first version of this
// guard reasoned that a required property with a default would be filled in, so materializing was
// safe — and shipped. builder-publish has, under two separate parents:
//
//	configurationRef: {type: object, required: ["name"], properties: {name, namespace}}
//
// which produced `default: {}` on configurationRef and a CRD the apiserver rejected outright:
//
//	spec...properties[repository].properties[configurationRef].default.name: Required value
//
// The generated CRD failed validation, so the CompositionDefinition could not sync at all — one bad
// parent takes down the whole definition, not just that field. Defaulting is a convenience; it must
// never cost the CRD its validity.
//
// Not "fixed" by synthesizing `{"name": <default>}` instead. That invents a value the author never
// wrote into a field they marked required, which is precisely the field where guessing is least
// welcome.
//
// "Any required property" means the AUTHORED set: a key ValuesDefaults dropped from `required` still
// counts, or the values would make this parent eligible for a stamp it does not get without them.
func safeToMaterialize(schema *apiextensionsv1.JSONSchemaProps, rpath string, relaxed map[string][]string) bool {
	return len(authoredRequired(schema, rpath, relaxed)) == 0
}
