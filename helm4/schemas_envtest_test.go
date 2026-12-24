//go:build envtest

package helm4

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// Schemas says what the API server says to a dry run of the same apply, for a built-in kind and for one with free
// parts, and never repeats a value.
func TestEnvtestSchemasAgreeWithTheServer(t *testing.T) {
	cfg := restConfig(t)
	ctx := context.Background()
	kc := kubernetes.NewForConfigOrDie(cfg)
	schemas := &Schemas{}
	served, err := schemas.Read(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const (
		deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"%s","namespace":"default","creationTimestamp":null},"spec":{"selector":{"matchLabels":{"a":"b"}},"template":{"metadata":{"labels":{"a":"b"}},"spec":{"containers":[{"name":"hunter2","image":"i"%s}]}}}}`
		crd        = `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"%s.agree.example"},"spec":{"group":"agree.example","scope":"Namespaced","names":{"kind":"K","plural":"%[1]s"},"versions":[{"name":"v1","served":true,"storage":true,"schema":{"openAPIV3Schema":{"type":"object"%s}}}]}}`
		secret     = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"%s","namespace":"default"},"stringData":{"a":"b"}%s}`
	)
	for _, c := range []struct{ name, doc, extra, says string }{
		{"clean", deployment, "", ""},
		{"null", deployment, `,"resources":null`, ""},
		{"quantity", deployment, `,"resources":{"limits":{"cpu":1,"memory":"1Gi"}}`, ""},
		{"undeclared", deployment, `,"bogus":"hunter3"`, ".spec.template.spec.containers[].bogus: field not declared in schema"},
		{"twice", deployment, `,"env":[{"name":"hunter2","value":"1"},{"name":"hunter2","value":"2"}]`, ".spec.template.spec.containers[].env: two entries with the same key"},
		{"type", deployment, `,"env":"hunter3"`, ".spec.template.spec.containers[].env: not of the type the schema declares"},
		{"crdclean", crd, `,"x-kubernetes-preserve-unknown-fields":true`, ""},
		{"crdundeclared", crd, `,"bogus":1`, "schema.openAPIV3Schema.bogus: field not declared in schema"},
		{"secretclean", secret, "", ""},
		{"secretundeclared", secret, `,"hunter3":"x"`, ".(name-withheld): field not declared in schema"},
	} {
		text := fmt.Sprintf(c.doc, c.name, c.extra)
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON([]byte(text)); err != nil {
			t.Fatal(err)
		}
		path := map[string]string{deployment: "/apis/apps/v1/namespaces/default/deployments/", crd: "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/", secret: "/api/v1/namespaces/default/secrets/"}[c.doc]
		server := kc.Discovery().RESTClient().Patch(types.ApplyPatchType).AbsPath(path+u.GetName()).
			Param("fieldManager", "x").Param("force", "true").Param("dryRun", "All").Body([]byte(text)).Do(ctx).Error()
		if server != nil && !strings.Contains(server.Error(), "failed to create typed patch object") {
			t.Fatalf("%s: control: the server refuses it for something else: %v", c.name, server)
		}
		err := served.Check(ctx, u)
		t.Logf("%s: server refuses %v, Schemas says %v", c.name, server != nil, err)
		var fe *FieldValidationError
		if (server != nil) != errors.As(err, &fe) || (err == nil) != (c.says == "") {
			t.Errorf("%s: the server says %v, Schemas %v", c.name, server, err)
		}
		if err != nil && (!strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "hunter")) {
			t.Errorf("%s: %q, want %q and no value", c.name, err, c.says)
		}
	}
	unserved := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "nobody.example/v1", "kind": "X", "metadata": map[string]any{"name": "x"}}}
	var fe *FieldValidationError
	if err := served.Check(ctx, unserved); err == nil || errors.As(err, &fe) {
		t.Errorf("a kind without a schema is neither a yes nor a refusal: %v", err)
	}
}
