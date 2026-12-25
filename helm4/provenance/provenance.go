// Package provenance is the Helm 4 port of the provenance check in plumbing/helm/getter
// (plumbing#72): it verifies a chart archive against its .prov file and a keyring with Helm's own
// Signatory.Verify, the check `helm pull --verify` runs. Helm 4 verifies from bytes, so unlike the
// Helm 3 version nothing is written to a temporary directory.
//
// The engine (helm4/engine) does not use it yet: it fetches charts with the root module's getter
// (plumbing/helm/getter), which verifies with Helm 3's copy of the same check. A consumer that fetches
// charts itself uses this package.
package provenance

import (
	"errors"
	"fmt"
	"path/filepath"

	chartv2loader "helm.sh/helm/v4/pkg/chart/v2/loader"
	hprov "helm.sh/helm/v4/pkg/provenance"

	"bytes"
)

var (
	// ErrProvenance is returned when the provenance does not verify.
	ErrProvenance = errors.New("chart provenance verification failed")
	// ErrNoKeyring is returned when verification is requested without a keyring.
	ErrNoKeyring = errors.New("chart provenance verification requested without a keyring")
)

// Verify checks prov against the keyring and chart against the sha256 prov signs for fileName.
func Verify(chart, prov []byte, fileName, keyring string) error {
	if keyring == "" {
		return ErrNoKeyring
	}
	sig, err := hprov.NewFromKeyring(keyring, "")
	if err != nil {
		return fmt.Errorf("%w: loading the keyring: %v", ErrProvenance, err)
	}
	if _, err := sig.Verify(chart, prov, filepath.Base(fileName)); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrProvenance, filepath.Base(fileName), err)
	}
	return nil
}

// ChartFileName is the name Helm signs an OCI chart under: <name>-<version>.tgz, from the chart's own
// Chart.yaml.
func ChartFileName(chart []byte) (string, error) {
	ch, err := chartv2loader.LoadArchive(bytes.NewReader(chart))
	if err != nil {
		return "", fmt.Errorf("%w: reading the chart's name and version: %v", ErrProvenance, err)
	}
	return ch.Metadata.Name + "-" + ch.Metadata.Version + ".tgz", nil
}
