package engine

import (
	"io"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	helmrelease "helm.sh/helm/v4/pkg/release"
	"helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type countingDriver struct {
	driver.Driver
	queries int
}

func (d *countingDriver) Query(l map[string]string) ([]helmrelease.Releaser, error) {
	d.queries++
	return d.Driver.Query(l)
}

type countingKube struct {
	fullKube
	builds []bool // validate, per call
}

func (k *countingKube) Build(r io.Reader, validate bool) (kube.ResourceList, error) {
	_, _ = io.ReadAll(r)
	k.builds = append(k.builds, validate)
	info := testInfo("", "v1", "ConfigMap", "cm")
	info.Object = &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"a": "1"}}}
	return kube.ResourceList{info}, nil
}

func TestPassReads(t *testing.T) {
	rc := (&client{}).withPassReads()

	// The storage: one question for all of a release's revisions, answered with copies, asked again after a write.
	inner := &countingDriver{Driver: driver.NewMemory()}
	st := storage.Init(&passDriver{Driver: inner, reads: rc.reads})
	for i, s := range []common.Status{common.StatusSuperseded, common.StatusDeployed, common.StatusFailed} {
		if err := st.Create(&release.Release{Name: "r", Namespace: "default", Version: i + 1, Info: &release.Info{Status: s}}); err != nil {
			t.Fatal(err)
		}
	}
	before := inner.queries
	last, err := lastRelease(st, "r")
	if err != nil || last.Version != 3 {
		t.Fatalf("last = %+v, %v", last, err)
	}
	last.Info.Status = "changed by the caller"
	dep, err := st.Deployed("r")
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := v1Release(dep); d.Version != 2 {
		t.Errorf("deployed = revision %d, want 2", d.Version)
	}
	if again, _ := lastRelease(st, "r"); again.Info.Status != common.StatusFailed {
		t.Errorf("a caller's change reached the next one: %s", again.Info.Status)
	}
	if n := inner.queries - before; n != 1 {
		t.Errorf("the storage was asked %d times, want once", n)
	}
	if _, err := lastRelease(st, "other"); err == nil {
		t.Error("a release that is not there was found")
	}
	if err := st.Create(&release.Release{Name: "r", Namespace: "default", Version: 4, Info: &release.Info{Status: common.StatusDeployed}}); err != nil {
		t.Fatal(err)
	}
	if now, _ := lastRelease(st, "r"); now.Version != 4 {
		t.Errorf("after a write the old answer is given: revision %d", now.Version)
	}

	// The objects: one parse per manifest, copies again, and never an unvalidated answer to a validated question.
	k := &countingKube{}
	pk := &passKube{fullKube: k, reads: rc.reads}
	build := func(m string, validate bool) *unstructured.Unstructured {
		t.Helper()
		l, err := pk.Build(strings.NewReader(m), validate)
		if err != nil || len(l) != 1 {
			t.Fatal(l, err)
		}
		return l[0].Object.(*unstructured.Unstructured)
	}
	_ = unstructured.SetNestedField(build("one", false).Object, "changed by the caller", "data", "a")
	if v, _, _ := unstructured.NestedString(build("one", false).Object, "data", "a"); v != "1" {
		t.Errorf("a caller's change reached the next one: %q", v)
	}
	build("one", true)
	build("one", false)
	build("two", true)
	build("two", false)
	if !slices.Equal(k.builds, []bool{false, true, true}) {
		t.Errorf("parses = %v, want: one, one validated, two validated", k.builds)
	}
}
