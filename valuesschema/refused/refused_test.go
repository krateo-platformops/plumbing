package refused

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/krateo-platformops/plumbing/helm"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const schema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["name"],
  "$defs": {"port": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}, "port": {"type": "integer", "maximum": 65535}}}},
  "properties": {
    "name":   {"type": "string", "minLength": 3},
    "a/b~c":  {"type": "string"},
    "image":  {"type": "object", "additionalProperties": false, "properties": {"tag": {"type": "string", "pattern": "^v"}, "pull": {"enum": ["Always", "Never"]}}},
    "ports":  {"type": "array", "items": {"$ref": "#/$defs/port"}},
    "labels": {"type": "object", "additionalProperties": {"type": "string"}},
    "teams":  {"type": "object", "patternProperties": {"^t-": {"type": "object", "properties": {"size": {"type": "integer"}}}}},
    "cpu":    {"anyOf": [{"type": "string"}, {"type": "integer"}]},
    "store":  {"oneOf": [{"type": "object", "required": ["disk"], "properties": {"disk": {"type": "string"}}}, {"type": "object", "required": ["bucket"], "properties": {"bucket": {"type": "string"}}}]},
    "mode":   {"allOf": [{"type": "string"}, {"const": "a"}]},
    "pair":   {"prefixItems": [{"type": "string"}, {"type": "object", "properties": {"n": {"type": "integer"}}}]},
    "never":  false,
    "tls":    {"type": "object", "properties": {"on": {"type": "boolean"}, "cert": {"type": "string"}}, "if": {"properties": {"on": {"const": true}}, "required": ["on"]}, "then": {"required": ["cert"]}}
  }
}`

type obj = map[string]any

func f(path string, fault helm.RefusedFault) helm.RefusedField {
	return helm.RefusedField{Path: path, Fault: fault}
}

func TestFields(t *testing.T) {
	for name, tc := range map[string]struct {
		values obj
		want   []helm.RefusedField
	}{
		"accepted":             {obj{}, nil},
		"wrong type":           {obj{"image": obj{"tag": 1}}, []helm.RefusedField{f("/image/tag", helm.RefusedWrongType)}},
		"pattern":              {obj{"image": obj{"tag": "SENTINEL"}}, []helm.RefusedField{f("/image/tag", helm.RefusedWrongFormat)}},
		"not in the list":      {obj{"image": obj{"pull": "SENTINEL"}}, []helm.RefusedField{f("/image/pull", helm.RefusedNotInList)}},
		"too short":            {obj{"name": "x"}, []helm.RefusedField{f("/name", helm.RefusedOutOfRange)}},
		"unknown at the top":   {obj{"SENTINEL": 1}, []helm.RefusedField{f("", helm.RefusedNotAllowed)}},
		"two unknown, one row": {obj{"image": obj{"SENTINEL": 1, "SENTINEL2": 1}}, []helm.RefusedField{f("/image", helm.RefusedNotAllowed)}},
		"a list entry through a reference": {obj{"ports": []any{obj{"name": "ok"}, obj{"port": 70000}}},
			[]helm.RefusedField{f("/ports/1/name", helm.RefusedMissing), f("/ports/1/port", helm.RefusedOutOfRange)}},
		"a key somebody chose":            {obj{"labels": obj{"SENTINEL": 1}}, []helm.RefusedField{f("/labels", helm.RefusedWrongType)}},
		"below a key that fits a pattern": {obj{"teams": obj{"t-SENTINEL": obj{"size": "x"}}}, []helm.RefusedField{f("/teams", helm.RefusedWrongType)}},
		"forms that agree":                {obj{"cpu": true}, []helm.RefusedField{f("/cpu", helm.RefusedWrongType)}},
		"forms that do not agree":         {obj{"store": obj{"x": 1}}, []helm.RefusedField{f("/store", helm.RefusedOther)}},
		"combined":                        {obj{"mode": "SENTINEL"}, []helm.RefusedField{f("/mode", helm.RefusedNotInList)}},
		"an entry with its own schema":    {obj{"pair": []any{"x", obj{"n": "y"}}}, []helm.RefusedField{f("/pair/1/n", helm.RefusedWrongType)}},
		"a field that is never allowed":   {obj{"never": 1}, []helm.RefusedField{f("/never", helm.RefusedNotAllowed)}},
		"required by a condition":         {obj{"tls": obj{"on": true}}, []helm.RefusedField{f("/tls/cert", helm.RefusedMissing)}},
		"escaped":                         {obj{"a/b~c": 1}, []helm.RefusedField{f("/a~1b~0c", helm.RefusedWrongType)}},
		"ordered": {obj{"name": 1, "cpu": true, "image": obj{"tag": 1, "x": 1}}, []helm.RefusedField{f("/cpu", helm.RefusedWrongType),
			f("/image", helm.RefusedNotAllowed), f("/image/tag", helm.RefusedWrongType), f("/name", helm.RefusedWrongType)}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := tc.values["name"]; !ok {
				tc.values["name"] = "web"
			}
			got := Fields(tc.values, []byte(schema))
			if len(got.Fields)+len(tc.want) > 0 && !reflect.DeepEqual(got.Fields, tc.want) || got.Total != len(tc.want) || got.Global {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			if strings.Contains(fmt.Sprint(got), "SENTINEL") {
				t.Errorf("something that was typed is named: %+v", got)
			}
		})
	}
	if got := Fields(obj{}, []byte(schema)); !reflect.DeepEqual(got.Fields, []helm.RefusedField{f("/name", helm.RefusedMissing)}) {
		t.Errorf("a missing field at the top: %+v", got)
	}
}

func TestFieldsGlobal(t *testing.T) {
	got := Fields(obj{"name": "web", "global": obj{}}, []byte(schema))
	if !got.Global || got.Total != 0 || len(got.Fields) != 0 {
		t.Errorf("global alone: %+v", got)
	}
	got = Fields(obj{"name": "web", "global": obj{}, "x": 1}, []byte(schema))
	if !got.Global || !reflect.DeepEqual(got.Fields, []helm.RefusedField{f("", helm.RefusedNotAllowed)}) {
		t.Errorf("global and another: %+v", got)
	}
	if got = Fields(obj{"global": 1}, []byte(`{"properties":{"global":false}}`)); !got.Global || got.Total != 0 {
		t.Errorf("global refused by its own schema: %+v", got)
	}
	names := []byte(`{"propertyNames":{"enum":["name"]}}`)
	if got = Fields(obj{"global": obj{}, "name": "web"}, names); !got.Global || got.Total != 0 {
		t.Errorf("global refused by its name: %+v", got)
	}
	if got = Fields(obj{"global": obj{}, "x": 1}, names); !got.Global || !reflect.DeepEqual(got.Fields, []helm.RefusedField{f("", helm.RefusedNotAllowed)}) {
		t.Errorf("global and another refused by their names: %+v", got)
	}
}

func TestFieldsPrefix(t *testing.T) {
	got := Fields(obj{"image": obj{"tag": 1}, "name": "web"}, []byte(schema), "db", "pool/er")
	if len(got.Fields) != 1 || got.Fields[0].Path != "/db/pool~1er/image/tag" {
		t.Errorf("%+v", got)
	}
}

func TestFieldsLimits(t *testing.T) {
	list := make([]any, MaxFields+20)
	for i := range list {
		list[i] = 1
	}
	if got := Fields(obj{"l": list}, []byte(`{"properties":{"l":{"items":{"type":"string"}}}}`)); len(got.Fields) != MaxFields || got.Total != len(list) {
		t.Errorf("%d fields of %d", len(got.Fields), got.Total)
	}
	long := strings.Repeat("k", MaxPath)
	got := Fields(obj{"a": obj{long: 1}}, []byte(`{"properties":{"a":{"properties":{"`+long+`":{"type":"string"}}}}}`))
	if len(got.Fields) != 1 || got.Fields[0].Path != "/a" {
		t.Errorf("a path that is too long: %.80v", got)
	}
}

// Whatever this check can't do, the caller keeps the refusal it already has.
func TestFieldsNothingToName(t *testing.T) {
	for name, s := range map[string]string{
		"not JSON":              "{",
		"not a schema":          `{"type": 5}`,
		"a reference to a host": `{"$ref": "https://example.com/s.json"}`,
		"a reference to a file": `{"$ref": "file:///etc/hosts"}`,
		"a reference to a urn":  `{"$ref": "urn:x:y"}`,
	} {
		if got := Fields(obj{"v": 1}, []byte(s)); !reflect.DeepEqual(got, Result{}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A panic in the check ends in the empty result: a list that is changed while it is read can cause one, and so can a
// fault in the library.
func TestFieldsPanic(t *testing.T) {
	validate = func(*jsonschema.Schema, any) error { panic("SENTINEL") }
	defer func() { validate = (*jsonschema.Schema).Validate }()
	if got := Fields(obj{}, []byte(schema)); !reflect.DeepEqual(got, Result{}) {
		t.Errorf("%+v", got)
	}
}
