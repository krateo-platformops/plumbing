// Package engine is plumbing/helm's Client on Helm 4: the counterpart of plumbing/helm/v3, with the same
// configs, results and errors, so that a consumer changes the import and not its calls.
//
// What a caller sees differently from plumbing/helm/v3:
//
//   - every write is a server-side apply with force and one field manager (helm4.WithFieldManager);
//   - a field the kind does not declare fails the operation before anything is written, because the API
//     server refuses it under every field-validation setting;
//   - Force and Recreate are refused (helm4.ReasonForceUnsupported, ReasonRecreateUnsupported);
//   - an operation needs a time limit: its own, or WithDefaultTimeout;
//   - Wait waits with Helm 4's status watcher until every child is ready, not only for some kinds;
//   - an uninstall names what Helm 4 leaves in place because its ownership marks are not this release's.
//
// What it does not do yet is refused with ReasonNotYet (unfinished.go), never skipped.
package engine
