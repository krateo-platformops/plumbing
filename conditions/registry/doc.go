// Package registry holds the Ready-reason registry: one schema-v1 file per writer, each a verbatim
// copy of the table that writer ships with a release, and the tests that hold those files against
// each other and against this module's conditions tables.
//
// A writer is a component that sets a Ready (or related) condition on a Krateo resource. Each
// file under writers/ lists the (type, status, reason) rows that writer produces and, for every
// row that is not status True, who clears it (clearsBy: controller, spec, metadata, outside,
// deliberate, or undetermined with the candidate routes listed under _undetermined).
// sources.json records where each file came from: the repository, the release tag, the path and
// the sha256 of the bytes. The files are copies, never edited here; a writer's change reaches the
// registry by moving its tag in sources.json and running go generate.
//
// The tests are hermetic. They check that the files match their manifest, follow schema v1, agree
// with conditions.IsTerminalReadyReason and conditions.IsDeliberateReadyReason, do not repeat a
// row across writers, and that every reason in the conditions tables is declared by a writer.
// The package exports nothing.
//
// Refresh (network, maintainers only):
//
//	go run ./conditions/registry/internal/fetch
package registry

//go:generate go run ./internal/fetch -dir .
