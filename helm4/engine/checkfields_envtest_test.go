//go:build envtest

package engine

func fieldsChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/crd.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gizmos.fields.krateo.io
spec:
  group: fields.krateo.io
  scope: Namespaced
  names: {kind: Gizmo, listKind: GizmoList, plural: gizmos, singular: gizmo}
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              size: {type: string}
              {{- if .Values.newer }}
              colour: {type: string}
              {{- end }}
`,
		"templates/cr.yaml": `{{- if .Values.cr }}
apiVersion: fields.krateo.io/v1
kind: Gizmo
metadata:
  name: {{ .Release.Name }}-g
spec:
  size: s
  {{- if .Values.newer }}
  colour: red
  {{- end }}
{{- end }}
`,
		"templates/twice.yaml": `{{- if .Values.twice }}
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}-svc
spec:
  ports:
  - {name: a, port: 80, protocol: TCP}
  - {name: b, port: 80, protocol: TCP}
{{- end }}
`,
		"templates/first.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-first\ndata: {twice: \"{{ .Values.twice }}\"}\n",
		// A Job of that name is there with another template, which cannot change: nobody may ask about it.
		"templates/job.yaml": `apiVersion: batch/v1
kind: Job
metadata:
  name: {{ .Release.Name }}-job
  annotations: {helm.sh/hook: post-delete}
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - {name: c, image: "i:{{ .Values.newer }}"}
`,
	}
}
