// Package envtestutil is the one place the root module's envtest tests decide what a missing
// apiserver means: a FAILURE, never a skip.
//
// A skipped test reports ok, so an envtest step whose KUBEBUILDER_ASSETS came back empty (a failed
// setup-envtest download, a changed output format, a recipe that applied the variable to one command
// only) used to go green without running a single apiserver test (plumbing#260 review; measured on
// helm/v3: 36 tests skipped). The envtest tests are only compiled under the envtest build tag, which
// is a request to run them, so asking for them without an apiserver is an error.
package envtestutil

import (
	"os"
	"testing"
)

// RequireAssets fails t when KUBEBUILDER_ASSETS is empty.
//
// A non-empty path that does not hold an apiserver is not checked here: envtest's own Start fails
// loudly on it in the caller, and that fails the test (the path is never opened by this package).
func RequireAssets(t testing.TB) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is empty: the envtest tests need a kube-apiserver and etcd (run via make test-envtest, which sets it), and a skip would read as a pass")
	}
}
