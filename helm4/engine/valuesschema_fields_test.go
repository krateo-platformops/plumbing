package engine

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	chart "helm.sh/helm/v4/pkg/chart/v2"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// The refusal names its fields, through an aliased subchart of a subchart, and its text is helm/v3's, character for character.
func TestValuesSchemaErrorNamesTheFields(t *testing.T) {
	inner := chartWith("inner", permissiveSchema)
	middle := chartWith("middle", "", inner)
	middle.Metadata.Dependencies = []*chart.Dependency{{Name: "inner", Version: "0.1.0", Alias: "cache"}}
	top := chartWith("top", permissiveSchema, middle)
	top.Metadata.Dependencies = []*chart.Dependency{{Name: "middle", Version: "0.1.0"}}

	err := validateValuesSchema(top, map[string]any{"middle": map[string]any{"cache": map[string]any{"replicas": "two"}}})
	var refused *helmconfig.ValuesSchemaError
	if !errors.As(err, &refused) || !errors.Is(err, helmconfig.ErrValuesSchema) {
		t.Fatalf("got %T: %v", err, err)
	}
	want := []helmconfig.RefusedField{{Path: "/middle/cache/replicas", Fault: helmconfig.RefusedWrongType}}
	if !reflect.DeepEqual(refused.Fields, want) || refused.Total != 1 || refused.GlobalNotAllowed {
		t.Errorf("got %+v", refused)
	}
	const text = "chart values do not satisfy the chart's values.schema.json: chart \"cache\": - at '/replicas': got string, want integer"
	if err.Error() != text {
		t.Errorf("the text changed:\n got %s\nwant %s", err, text)
	}
	if err := validateValuesSchema(top, map[string]any{}); err != nil {
		t.Errorf("control: %v", err)
	}
}

// Helm gives every subchart a `global`. That is said apart from the fields.
func TestValuesSchemaErrorGlobal(t *testing.T) {
	err := validateValuesSchema(chartWith("outer", "", chartWith("inner", strictSchema)), map[string]any{})
	var refused *helmconfig.ValuesSchemaError
	if !errors.As(err, &refused) || !refused.GlobalNotAllowed || refused.Total != 0 || len(refused.Fields) != 0 {
		t.Fatalf("got %+v", err)
	}
	if !strings.Contains(err.Error(), "remove `additionalProperties: false`") {
		t.Errorf("the advice is gone: %v", err)
	}
}
