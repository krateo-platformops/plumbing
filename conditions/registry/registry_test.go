package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

// exemptions are table reasons that no writer file declares.
//
// TerminalByDesign is a convention any child declares explicitly (see the ReasonTerminalByDesign
// comment in conditions/conditions.go): the child chooses to rest at Ready=False and says so with
// this reason, so it belongs to no one writer's table.
//
// FieldsRefused is temporary: its writer's table is not published yet, so there is no ref to pin. Once
// the writer file declares it, this exemption is reported as stale and has to go.
var exemptions = map[string]string{
	conditions.ReasonTerminalByDesign: "a convention any child declares explicitly, not owned by one writer",
	"FieldsRefused":                   "the composition-dynamic-controller's table that declares it is not published yet",
}

func liveTables() tables {
	t := tables{
		terminal:   conditions.IsTerminalReadyReason,
		deliberate: conditions.IsDeliberateReadyReason,
		exempt:     exemptions,
	}
	for _, r := range conditions.TerminalReadyReasons() {
		t.terminalRows = append(t.terminalRows, r.Reason)
	}
	for _, r := range conditions.DeliberateReadyReasons() {
		t.deliberateRows = append(t.deliberateRows, statusReason{r.Reason, r.Status})
	}
	return t
}

func load(t *testing.T) ([]source, []file) {
	t.Helper()
	raw, err := os.ReadFile("sources.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest []source
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("sources.json: %v", err)
	}
	if !sort.SliceIsSorted(manifest, func(i, j int) bool { return manifest[i].Writer < manifest[j].Writer }) {
		t.Errorf("sources.json: entries are not sorted by writer")
	}
	paths, err := filepath.Glob(filepath.Join("writers", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files []file
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parseFile(filepath.Base(p), b)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(manifest) != 6 || len(files) != 6 {
		t.Fatalf("want 6 sources and 6 writer files, have %d and %d", len(manifest), len(files))
	}
	for _, f := range files {
		if n := len(f.rows("reasons")); n == 0 {
			t.Fatalf("%s: no rows in reasons; the checks would pass over nothing", f.name)
		}
	}
	return manifest, files
}

func report(t *testing.T, name string, r result) {
	t.Helper()
	for _, v := range r.violations {
		t.Errorf("%s", v)
	}
	if r.inspected == 0 {
		t.Errorf("%s inspected nothing", name)
	}
	t.Logf("%s: inspected %d, skipped %d non-Ready, %d violations", name, r.inspected, r.skipped, len(r.violations))
}

func TestProvenance(t *testing.T) {
	manifest, files := load(t)
	report(t, "provenance", checkProvenance(manifest, files))
}

func TestSchemaV1Shape(t *testing.T) {
	_, files := load(t)
	var all result
	rows := 0
	for _, f := range files {
		r := checkShape(f)
		all.violations = append(all.violations, r.violations...)
		all.inspected += r.inspected
		rows += len(f.rows("reasons"))
		t.Logf("%s: %d rows", f.name, len(f.rows("reasons")))
	}
	t.Logf("%d rows in total", rows)
	report(t, "shape", all)
}

func TestConsistentWithConditionsTables(t *testing.T) {
	_, files := load(t)
	var all result
	for _, f := range files {
		r := checkConsistency(f, liveTables())
		all.violations = append(all.violations, r.violations...)
		all.inspected += r.inspected
		all.skipped += r.skipped
	}
	report(t, "consistency", all)
}

func TestNoDuplicateRowsAcrossWriters(t *testing.T) {
	_, files := load(t)
	report(t, "duplicates", checkNoDuplicates(files))
}

func TestEveryTableReasonIsDeclared(t *testing.T) {
	_, files := load(t)
	tb := liveTables()
	t.Logf("%d terminal and %d deliberate rows", len(conditions.TerminalReadyReasons()), len(conditions.DeliberateReadyReasons()))
	report(t, "coverage", checkCoverage(files, tb))
}
