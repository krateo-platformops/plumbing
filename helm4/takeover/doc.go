// Package takeover holds the test that runs Helm 3 and Helm 4 on the same releases: what the update of a
// platform from plumbing/helm/v3 to plumbing/helm4/engine does, and the way back. It has a module of its own so
// that helm4 does not require helm.sh/helm/v3 for a test. Nothing imports it, and it is never tagged; the
// replace directives make it test the checkout it is in.
package takeover
