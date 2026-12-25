package helm

import (
	"testing"

	"k8s.io/client-go/rest"
)

func TestRESTClientGetterUsesProvidedNamespace(t *testing.T) {
	getter := NewRESTClientGetterWithCachedClients("demo-namespace", nil, nil, nil)

	ns, _, err := getter.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		t.Fatalf("expected namespace lookup to succeed: %v", err)
	}

	if ns != "demo-namespace" {
		t.Fatalf("expected namespace %q, got %q", "demo-namespace", ns)
	}
}

// cli-runtime writes its defaults into the config it gets (RESTMapping, ClientForMapping), and one client
// runs several operations at the same time.
func TestToRESTConfigIsACopy(t *testing.T) {
	own := &rest.Config{Host: "https://example.invalid"}
	got, err := NewRESTClientGetter("ns", nil, own).ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	got.APIPath = "/api"
	if own.APIPath != "" {
		t.Error("a write into the returned config reaches the client's own")
	}
}
