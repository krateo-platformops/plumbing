package conditions_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"sort"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

func readTablesFile(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(conditions.TablesFile)
	if err != nil {
		t.Fatalf("read %s: %v (run `go generate ./conditions/...`)", conditions.TablesFile, err)
	}
	return b
}

func TestTablesFileEqualsGeneratedBytes(t *testing.T) {
	want, err := conditions.TablesJSON()
	if err != nil {
		t.Fatal(err)
	}
	if got := readTablesFile(t); !bytes.Equal(got, want) {
		t.Fatalf("conditions/%s differs from the Go tables: run `go generate ./conditions/...` and commit the result", conditions.TablesFile)
	}
}

func TestTablesDigestRecomputedFromTheFile(t *testing.T) {
	var doc struct {
		TablesDigest string `json:"tablesDigest"`
		Terminal     []struct {
			Reason     string `json:"reason"`
			NeedsFalse bool   `json:"needsFalse"`
		} `json:"terminal"`
		Deliberate []struct {
			Reason string `json:"reason"`
			Status string `json:"status"`
		} `json:"deliberate"`
	}
	if err := json.Unmarshal(readTablesFile(t), &doc); err != nil {
		t.Fatal(err)
	}
	if !sort.SliceIsSorted(doc.Terminal, func(i, j int) bool { return doc.Terminal[i].Reason < doc.Terminal[j].Reason }) ||
		!sort.SliceIsSorted(doc.Deliberate, func(i, j int) bool { return doc.Deliberate[i].Reason < doc.Deliberate[j].Reason }) {
		t.Fatal("rows are not sorted by reason")
	}
	b, err := json.Marshal(struct {
		Terminal   any `json:"terminal"`
		Deliberate any `json:"deliberate"`
	}{doc.Terminal, doc.Deliberate})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if want := "sha256:" + hex.EncodeToString(sum[:]); doc.TablesDigest != want {
		t.Fatalf("tablesDigest = %s, recomputed %s", doc.TablesDigest, want)
	}
}

func TestTablesCountsAndDisjointness(t *testing.T) {
	var doc conditions.TablesDocument
	if err := json.Unmarshal(readTablesFile(t), &doc); err != nil {
		t.Fatal(err)
	}
	needs := 0
	seen := map[string]bool{}
	for _, r := range doc.Terminal {
		if r.NeedsFalse {
			needs++
		}
		seen[r.Reason] = true
	}
	if len(doc.Terminal) != 36 || needs != 25 || len(doc.Terminal)-needs != 11 {
		t.Fatalf("terminal rows = %d (needsFalse %d, any %d), want 36 (25, 11)", len(doc.Terminal), needs, len(doc.Terminal)-needs)
	}
	if len(doc.Deliberate) != 4 {
		t.Fatalf("deliberate rows = %d, want 4", len(doc.Deliberate))
	}
	for _, r := range doc.Deliberate {
		if seen[r.Reason] {
			t.Errorf("reason %q is in both the terminal and the deliberate table", r.Reason)
		}
		if r.Status == "" {
			t.Errorf("deliberate row %q has no status", r.Reason)
		}
	}
}

func TestTablesFileHasExactlyTheFiveTopLevelKeys(t *testing.T) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(readTablesFile(t), &m); err != nil {
		t.Fatal(err)
	}
	want := []string{"deliberate", "schemaVersion", "source", "tablesDigest", "terminal"}
	var got []string
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	if len(got) != len(want) {
		t.Fatalf("top-level keys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("top-level keys = %v, want %v", got, want)
		}
	}
}
