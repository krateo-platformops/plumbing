package provenance

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	hprov "helm.sh/helm/v4/pkg/provenance"
)

func newKeys(t *testing.T, name string) (keyring, keyfile string) {
	t.Helper()
	e, err := openpgp.NewEntity(name, "p2.1 test", name+"@example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	var priv, pub bytes.Buffer
	if err := e.SerializePrivate(&priv, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.Serialize(&pub); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyring, keyfile = filepath.Join(dir, "pub.gpg"), filepath.Join(dir, "sec.gpg")
	if err := os.WriteFile(keyring, pub.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyfile, priv.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

func chartTgz(t *testing.T, name, version, val string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ p, b string }{
		{name + "/Chart.yaml", "apiVersion: v2\nname: " + name + "\nversion: " + version + "\n"},
		{name + "/templates/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  k: \"" + val + "\"\n"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.p, Mode: 0o644, Size: int64(len(f.b))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(f.b))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// The control (a chart signed by a key in the keyring verifies) comes first in each table, so a
// refusal below cannot be a fixture that never verified.
func TestVerify(t *testing.T) {
	ownerRing, ownerKey := newKeys(t, "owner")
	strangerRing, _ := newKeys(t, "stranger")
	chart := chartTgz(t, "mychart", "0.1.0", "a")
	sig, err := hprov.NewFromFiles(ownerKey, ownerRing)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := ChartFileName(chart)
	if err != nil || meta != "mychart-0.1.0.tgz" {
		t.Fatalf("ChartFileName = %q, %v", meta, err)
	}
	prov, err := sig.ClearSign(chart, meta, []byte("name: mychart\nversion: 0.1.0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(chart, []byte(prov), meta, ownerRing); err != nil {
		t.Fatalf("control: a chart signed by a key in the keyring was refused: %v", err)
	}
	if err := Verify(chartTgz(t, "mychart", "0.1.0", "b"), []byte(prov), meta, ownerRing); !errors.Is(err, ErrProvenance) {
		t.Errorf("an altered chart: %v", err)
	}
	if err := Verify(chart, []byte(prov), meta, strangerRing); !errors.Is(err, ErrProvenance) {
		t.Errorf("a key not in the keyring: %v", err)
	}
	if err := Verify(chart, []byte(prov), "other-0.1.0.tgz", ownerRing); !errors.Is(err, ErrProvenance) {
		t.Errorf("a different file name: %v", err)
	}
	if err := Verify(chart, []byte(prov), meta, ""); !errors.Is(err, ErrNoKeyring) {
		t.Errorf("no keyring: %v", err)
	}
	if err := Verify(chart, []byte("not a prov"), meta, ownerRing); !errors.Is(err, ErrProvenance) {
		t.Errorf("garbage provenance: %v", err)
	}
}
