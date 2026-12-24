// Package helm4 is plumbing's Helm 4 layer: the successor of plumbing/helm/v3 for the
// composition-dynamic-controller, chart-inspector and core-provider (core-provider#734).
//
// It is a NESTED MODULE (github.com/krateo-platformops/plumbing/helm4) with its own go.mod, because
// Helm 4 needs k8s.io/* 0.37 and controller-runtime 0.25 and the root module's other consumers must
// not be forced onto them at their next plumbing bump. It may import the root module's packages at a
// released version; it never carries a replace directive in a committed state. Tags are helm4/v0.x.y.
//
// P2.1 is the module skeleton and its types. What the library enforces, so that a caller cannot get
// it wrong:
//
//   - every mutating path (install, upgrade, rollback, stuck-state recovery, takeover, drift repair)
//     applies server-side, with ServerSideApply set EXPLICITLY. It is not an option, and it does not
//     rely on Helm 4's default, which is "auto" on upgrade and rollback and keeps a release that Helm
//     3 installed on client-side apply (core-provider#734, P0.3/P0.5);
//   - the field manager is required (WithFieldManager), force-conflicts is an explicit option that
//     defaults to false (WithForceConflicts), field validation is Strict unless chosen otherwise
//     (WithFieldValidation);
//   - drift repair takes the FULL rendered manifest (RepairDrift), never a patch or a subset;
//   - the takeover from client-side managers goes through ConvertManagedFields before its first
//     server-side apply (Client.Takeover);
//   - what is not proven refuses with an exported Reason (RefusedError) instead of succeeding.
//
// P2.2 is the wait. Every action sets WaitStrategy, WaitOptions and an explicit Timeout (Helm's
// defaults are never relied on, and a source guard checks it); install and upgrade wait with the
// status watcher until every child is ready (decision D4) and a Krateo CR is judged by its Ready
// condition; rollback, recovery and uninstall use hookOnly, whose WaitForDelete this package makes
// real. See WaitStrategy, DefaultOperationTimeout, WithKrateoGroups and WaitError.
//
// P2.3 is the engine (package engine): plumbing/helm's Client on Helm 4, so that a consumer changes the
// import and not its calls. It builds every action through EnforceInstall, EnforceUpgrade,
// EnforceRollback and EnforceUninstall of this package, so the rules above hold there too. Schemas reads
// the cluster's published schemas, with which the engine finds undeclared fields before it writes.
package helm4
