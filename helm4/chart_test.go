package helm4

import (
	"fmt"

	"helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
)

// testChart builds an in-memory chart API v2 chart whose templates are name -> content.
func testChart(name, version string, templates map[string]string) *chartv2.Chart {
	c := &chartv2.Chart{
		Metadata: &chartv2.Metadata{APIVersion: "v2", Name: name, Version: version, Type: "application"},
		Values:   map[string]any{},
	}
	for n, d := range templates {
		c.Templates = append(c.Templates, &common.File{Name: "templates/" + n, Data: []byte(d)})
	}
	return c
}

// cmTemplate is a ConfigMap whose data is the given key/value pairs.
func cmTemplate(name string, kv map[string]string) string {
	s := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\ndata:\n", name)
	if len(kv) == 0 {
		return s + "  {}\n"
	}
	for k, v := range kv {
		s += fmt.Sprintf("  %s: %q\n", k, v)
	}
	return s
}
