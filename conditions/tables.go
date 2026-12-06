package conditions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

//go:generate go run ./internal/gentables

// TablesFile is the name, inside this package's directory, of the committed JSON of the terminal and
// deliberate tables. It is GENERATED (go generate ./conditions/...) and a test fails when it differs from
// the Go tables, so a reader that is not Go reads the authoritative sets at a pinned tag.
const TablesFile = "ready-reasons-tables.json"

// TablesSchemaVersion is the document's schemaVersion. It changes only when the file's shape does.
const TablesSchemaVersion = 1

// TablesSource names where the tables come from.
type TablesSource struct {
	Module  string `json:"module"`
	Package string `json:"package"`
}

// TerminalRow is one row of the terminal table in the JSON document. NeedsFalse is always written.
type TerminalRow struct {
	Reason     string `json:"reason"`
	NeedsFalse bool   `json:"needsFalse"`
}

// DeliberateRow is one row of the deliberate table in the JSON document. Status is always written.
type DeliberateRow struct {
	Reason string `json:"reason"`
	Status string `json:"status"`
}

// tablesDigested is the value TablesDigest hashes. Field order is the digest's key order.
type tablesDigested struct {
	Terminal   []TerminalRow   `json:"terminal"`
	Deliberate []DeliberateRow `json:"deliberate"`
}

// TablesDocument is the committed JSON document (ready-reasons-tables.json).
//
// DIGEST DEFINITION, so a reader can recompute it: TablesDigest is "sha256:" followed by the lowercase
// hex of the SHA-256 of the compact JSON (encoding/json Marshal, no indentation, no trailing newline) of an
// object with EXACTLY two keys in this order, "terminal" then "deliberate", whose values are the document's
// own two arrays, rows sorted by reason in byte order, each terminal row {"reason","needsFalse"} and each
// deliberate row {"reason","status"}.
//
// There is deliberately NO version or commit field: the file is committed before the tag that publishes it
// exists, so it could not name that tag. A reader knows the version because it read the file at a pinned tag.
type TablesDocument struct {
	SchemaVersion int             `json:"schemaVersion"`
	Source        TablesSource    `json:"source"`
	TablesDigest  string          `json:"tablesDigest"`
	Terminal      []TerminalRow   `json:"terminal"`
	Deliberate    []DeliberateRow `json:"deliberate"`
}

// Tables builds the document from TerminalReadyReasons and DeliberateReadyReasons.
func Tables() TablesDocument {
	d := tablesDigested{Terminal: []TerminalRow{}, Deliberate: []DeliberateRow{}}
	for _, r := range TerminalReadyReasons() {
		d.Terminal = append(d.Terminal, TerminalRow{Reason: r.Reason, NeedsFalse: r.NeedsFalse})
	}
	for _, r := range DeliberateReadyReasons() {
		d.Deliberate = append(d.Deliberate, DeliberateRow{Reason: r.Reason, Status: r.Status})
	}
	// The accessors sort; sorting again keeps the file's order independent of them.
	sort.Slice(d.Terminal, func(i, j int) bool { return d.Terminal[i].Reason < d.Terminal[j].Reason })
	sort.Slice(d.Deliberate, func(i, j int) bool { return d.Deliberate[i].Reason < d.Deliberate[j].Reason })
	b, err := json.Marshal(d)
	if err != nil {
		panic(err) // plain strings and bools cannot fail to marshal
	}
	sum := sha256.Sum256(b)
	return TablesDocument{
		SchemaVersion: TablesSchemaVersion,
		Source:        TablesSource{Module: "github.com/krateo-platformops/plumbing", Package: "conditions"},
		TablesDigest:  "sha256:" + hex.EncodeToString(sum[:]),
		Terminal:      d.Terminal,
		Deliberate:    d.Deliberate,
	}
}

// TablesJSON returns the exact bytes of the committed file: Tables, indented by 2 spaces, with a trailing newline.
func TablesJSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(Tables()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
