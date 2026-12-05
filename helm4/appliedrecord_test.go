package helm4

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
)

type goldenIn struct {
	Name     string            `json:"name"`
	Version  int               `json:"version"`
	Manifest string            `json:"manifest"`
	Status   string            `json:"status"`
	Labels   map[string]string `json:"labels"`
}

type goldenOut struct {
	In               goldenIn          `json:"in"`
	Digest           string            `json:"digest"`
	Marked           map[string]string `json:"marked"`
	HasRecordMarked  bool              `json:"hasRecordMarked"`
	Unmarked         map[string]string `json:"unmarked"`
	HasRecordInput   bool              `json:"hasRecordInput"`
	BaselineInput    string            `json:"baselineInput"`
	BaselineKnownIn  bool              `json:"baselineKnownInput"`
	BaselineMarked   string            `json:"baselineMarked"`
	BaselineKnownMkd bool              `json:"baselineKnownMarked"`
}

func mkRelease(in goldenIn) *releasev1.Release {
	labels := map[string]string{}
	for k, v := range in.Labels {
		labels[k] = v
	}
	return &releasev1.Release{Name: in.Name, Version: in.Version, Manifest: in.Manifest, Labels: labels,
		Info: &releasev1.Info{Status: releasecommon.Status(in.Status)}}
}

// TestAppliedRecordGolden requires the Helm 4 port of the applied record to reproduce, byte for byte,
// the file produced by running plumbing/helm/v3's own code on the same inputs
// (helm4/hack/gen-applied-golden.sh). A rolled-back Helm 3 build must read what this build recorded.
func TestAppliedRecordGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/applied-record-inputs.json")
	if err != nil {
		t.Fatal(err)
	}
	var ins []goldenIn
	if err := json.Unmarshal(raw, &ins); err != nil {
		t.Fatal(err)
	}
	var outs []goldenOut
	for _, in := range ins {
		if in.Labels[AppliedManifestLabel] == "PLACEHOLDER-MATCHING-DIGEST" {
			in.Labels[AppliedManifestLabel] = appliedDigest(in.Name, in.Version, in.Manifest)
		}
		o := goldenOut{In: in, Digest: appliedDigest(in.Name, in.Version, in.Manifest)}
		r := mkRelease(in)
		o.HasRecordInput = hasAppliedRecord(r)
		o.BaselineInput, o.BaselineKnownIn = appliedBaseline(r)
		markApplied(r, true)
		o.Marked, o.HasRecordMarked = r.Labels, hasAppliedRecord(r)
		o.BaselineMarked, o.BaselineKnownMkd = appliedBaseline(r)
		markApplied(r, false)
		o.Unmarked = r.Labels
		outs = append(outs, o)
	}
	got, err := json.MarshalIndent(outs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	want, err := os.ReadFile("testdata/applied-record-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 7 {
		t.Fatalf("the inputs hold %d cases, want 7: the golden file and this count move together", len(outs))
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the applied record differs from what plumbing/helm/v3 writes.\n got: %s\nwant: %s", got, want)
	}
}

// TestAppliedRecordLabelKeyIsHelm3s pins the label key, which the digest test does not cover.
func TestAppliedRecordLabelKeyIsHelm3s(t *testing.T) {
	if AppliedManifestLabel != "plumbing.krateo.io/applied-manifest" {
		t.Fatalf("AppliedManifestLabel = %q", AppliedManifestLabel)
	}
}
