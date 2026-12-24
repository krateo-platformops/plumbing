//go:build envtest

package engine

const nullsSpec = `
  arr: null
  str: null
  strdef: null
  nul: null
  nuldef: null
  size: {{ .Values.size | default 1 }}
  free: {a: null, b: 2.50}
  list:
  - {name: a, str: null}
  - {name: b, str: x}
  byname: {k: null, l: other}
  obj: {inner: null, kept: z}
`

func nullsChart() map[string]string {
	cr := func(name, meta string) string {
		return "apiVersion: nulls.krateo.io/v1\nkind: Thing\nmetadata:\n  name: " + name + meta + "\nspec:" + nullsSpec
	}
	return map[string]string{
		"Chart.yaml":          chartYAML,
		"templates/cr.yaml":   cr("{{ .Release.Name }}-cr", ""),
		"templates/hook.yaml": cr("{{ .Release.Name }}-hook", "\n  annotations: {helm.sh/hook: \"pre-install,pre-upgrade\"}"),
		"templates/bad.yaml": "{{ if .Values.bad }}\napiVersion: nulls.krateo.io/v1\nkind: Thing\nmetadata: {name: {{ .Release.Name }}-bad}\n" +
			"spec: {arr: text, str: null}\n{{ end }}",
	}
}
