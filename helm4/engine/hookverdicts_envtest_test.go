//go:build envtest

package engine

import (
	"fmt"
)

func hookedBinding(name, events, policy string) string {
	d := fmt.Sprintf(`apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .Release.Name }}-%s
  namespace: default
  annotations:
    helm.sh/hook: %s
`, name, events)
	if policy != "" {
		d += "    helm.sh/hook-delete-policy: " + policy + "\n"
	}
	return d + `roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view}
subjects:
- {kind: ServiceAccount, name: {{ .Values.who | default "a" }}, namespace: default}
`
}
