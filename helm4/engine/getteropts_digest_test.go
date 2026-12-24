package engine

import (
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

// The client fetches every chart through getter.Get with buildGetterOpts' options, so ActionConfig.Digest
// reaches the OCI getter only if it is turned into getter.WithDigest here.
func TestBuildGetterOpts_CarriesDigest(t *testing.T) {
	c := &client{}
	apply := func(cfg *helmconfig.ActionConfig) getter.GetOptions {
		var o getter.GetOptions
		for _, opt := range c.buildGetterOpts(cfg) {
			if err := opt(&o); err != nil {
				t.Fatal(err)
			}
		}
		return o
	}
	d := "sha256:" + "ab12cd34ab12cd34ab12cd34ab12cd34ab12cd34ab12cd34ab12cd34ab12cd34"
	if got := apply(&helmconfig.ActionConfig{ChartVersion: "1.0.0", Digest: d}); got.Digest != d || got.Version != "1.0.0" {
		t.Fatalf("Digest=%q Version=%q", got.Digest, got.Version)
	}
	if got := apply(&helmconfig.ActionConfig{ChartVersion: "1.0.0"}); got.Digest != "" {
		t.Fatalf("unset Digest became %q", got.Digest)
	}
}
