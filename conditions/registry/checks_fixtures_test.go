package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// These tests feed each check a small bad fixture and require the violation to be reported, so the
// checks over the real files are known to bite.

const goodFile = `{
 "schemaVersion": 1, "writer": "w", "_note": "x",
 "reasons": [
  {"reason":"Fine","type":"Ready","status":"True","writer":"w"},
  {"reason":"Wait","type":"Ready","status":"False","writer":"w","clearsBy":"controller"},
  {"reason":"Stuck","type":"Ready","status":"False","writer":"w","clearsBy":"spec"},
  {"reason":"Rest","type":"Ready","status":"Unknown","writer":"w","clearsBy":"deliberate"},
  {"reason":"Either","type":"Ready","status":"False","writer":"w","clearsBy":"undetermined"}
 ],
 "_undetermined": {"Ready/Either": {"routes":["controller","spec"],"why":"depends"}}
}`

func fx(t *testing.T, name, body string) file {
	t.Helper()
	f, err := parseFile(name, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func fixtureTables() tables {
	return tables{
		terminal:       func(s, r string) bool { return s != "True" && r == "Stuck" },
		deliberate:     func(s, r string) bool { return s == "Unknown" && r == "Rest" },
		terminalRows:   []string{"Stuck"},
		deliberateRows: []statusReason{{"Rest", "Unknown"}},
		exempt:         map[string]string{},
	}
}

func wantViolation(t *testing.T, r result, substr string) {
	t.Helper()
	for _, v := range r.violations {
		if strings.Contains(v, substr) {
			return
		}
	}
	t.Errorf("no violation containing %q; got %q", substr, r.violations)
}

func TestFixtureGoodPasses(t *testing.T) {
	f := fx(t, "w.json", goodFile)
	for name, r := range map[string]result{
		"shape":       checkShape(f),
		"consistency": checkConsistency(f, fixtureTables()),
		"duplicates":  checkNoDuplicates([]file{f}),
		"coverage":    checkCoverage([]file{f}, fixtureTables()),
	} {
		if len(r.violations) != 0 || r.inspected == 0 {
			t.Errorf("%s: inspected %d, violations %q", name, r.inspected, r.violations)
		}
	}
}

func TestFixtureShapeBites(t *testing.T) {
	mut := func(old, new string) file { return fx(t, "w.json", strings.Replace(goodFile, old, new, 1)) }
	cases := []struct{ name, old, new, want string }{
		{"bad clearsBy", `"clearsBy":"spec"`, `"clearsBy":"nobody"`, "not one of"},
		{"clearsBy on True", `"status":"True","writer":"w"`, `"status":"True","writer":"w","clearsBy":"spec"`, "want exactly"},
		{"clearsBy missing", `"writer":"w","clearsBy":"spec"`, `"writer":"w"`, "want exactly"},
		{"extra row key", `"clearsBy":"spec"`, `"clearsBy":"spec","verdict":"x"`, "want exactly"},
		{"schemaVersion", `"schemaVersion": 1`, `"schemaVersion": 2`, "schemaVersion"},
		{"top-level key", `"_note": "x"`, `"note": "x"`, "unexpected top-level key"},
		{"row writer", `"reason":"Stuck","type":"Ready","status":"False","writer":"w"`, `"reason":"Stuck","type":"Ready","status":"False","writer":"other"`, "row writer"},
		{"duplicate row", `{"reason":"Fine","type":"Ready","status":"True","writer":"w"},`, `{"reason":"Fine","type":"Ready","status":"True","writer":"w"},{"reason":"Fine","type":"Ready","status":"True","writer":"w"},`, "duplicate"},
		{"one route", `["controller","spec"]`, `["controller"]`, "at least 2"},
		{"unsorted routes", `["controller","spec"]`, `["spec","controller"]`, "not sorted"},
		{"repeated route", `["controller","spec"]`, `["spec","spec"]`, "repeated"},
		{"deliberate route", `["controller","spec"]`, `["controller","deliberate"]`, "route"},
		{"empty why", `"why":"depends"`, `"why":""`, "why is empty"},
		{"extra undetermined key", `"why":"depends"`, `"why":"depends","x":1`, "want exactly [routes why]"},
		{"entry without row", `"Ready/Either"`, `"Ready/Nothing"`, "matches 0 undetermined rows"},
		{"row without entry", `"_undetermined": {"Ready/Either"`, `"_undetermined": {"Ready/Other": {"routes":["controller","spec"],"why":"y"}, "Ready/Either"`, "matches 0 undetermined rows"},
		{"non-Ready row in reasons", `"reason":"Stuck","type":"Ready"`, `"reason":"Stuck","type":"Synced"`, `type "Synced" in reasons; reasons holds only Ready rows`},
		{"listed but not undetermined", `"clearsBy":"undetermined"}`, `"clearsBy":"spec"}`, "listed in _undetermined but clearsBy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantViolation(t, checkShape(mut(c.old, c.new)), c.want) })
	}
	t.Run("undetermined row not listed", func(t *testing.T) {
		f := mut(`"_undetermined": {"Ready/Either": {"routes":["controller","spec"],"why":"depends"}}`, `"_undetermined": {}`)
		wantViolation(t, checkShape(f), "not in _undetermined")
	})
	t.Run("nonReadyRows count toward undetermined", func(t *testing.T) {
		f := mut(`"_undetermined": {`, `"_nonReadyRows": [{"reason":"Late","type":"Synced","status":"False","writer":"w","clearsBy":"undetermined"}], "_undetermined": {`)
		wantViolation(t, checkShape(f), "Synced/Late")
	})
}

func TestFixtureConsistencyBites(t *testing.T) {
	mut := func(old, new string) file { return fx(t, "w.json", strings.Replace(goodFile, old, new, 1)) }
	tb := fixtureTables()
	wantViolation(t, checkConsistency(mut(`"clearsBy":"spec"`, `"clearsBy":"controller"`), tb), "terminal in plumbing's table")
	wantViolation(t, checkConsistency(mut(`"clearsBy":"spec"`, `"clearsBy":"deliberate"`), tb), "terminal in plumbing's table")
	wantViolation(t, checkConsistency(mut(`"clearsBy":"deliberate"`, `"clearsBy":"spec"`), tb), "deliberate in plumbing's table, clearsBy spec")
	wantViolation(t, checkConsistency(mut(`"clearsBy":"controller"`, `"clearsBy":"spec"`), tb), "missing from plumbing's tables")
	wantViolation(t, checkConsistency(mut(`["controller","spec"]`, `["metadata","spec"]`), tb), "missing from plumbing's tables")
}

func TestFixtureDuplicatesBite(t *testing.T) {
	a := fx(t, "a.json", `{"writer":"w","reasons":[{"reason":"R","type":"Ready","status":"False","writer":"w","clearsBy":"spec"}]}`)
	b := fx(t, "b.json", `{"writer":"w","reasons":[{"reason":"R","type":"Ready","status":"False","writer":"w","clearsBy":"spec"}]}`)
	r := checkNoDuplicates([]file{a, b})
	wantViolation(t, r, "same (writer, type, status, reason)")
	wantViolation(t, r, `writer "w": appears in 2 files`)
	// The same row written by a different writer is allowed.
	c := fx(t, "c.json", `{"writer":"v","reasons":[{"reason":"R","type":"Ready","status":"False","writer":"v","clearsBy":"spec"}]}`)
	if r := checkNoDuplicates([]file{a, c}); len(r.violations) != 0 {
		t.Errorf("different writers, same row: %q", r.violations)
	}
}

func TestFixtureCoverageBites(t *testing.T) {
	f := fx(t, "w.json", goodFile)
	tb := fixtureTables()
	tb.terminalRows = append(tb.terminalRows, "Orphan")
	wantViolation(t, checkCoverage([]file{f}, tb), "terminal row Orphan is covered by no writer row")
	tb.exempt = map[string]string{"Stuck": "why"}
	wantViolation(t, checkCoverage([]file{f}, tb), "stale exemption")
	tb.exempt = map[string]string{"Gone": "why"}
	wantViolation(t, checkCoverage([]file{f}, tb), "Gone is not a reason")
}

func TestFixtureProvenanceBites(t *testing.T) {
	f := fx(t, "w.json", goodFile)
	sum := sha256.Sum256(f.raw)
	good := source{Writer: "w", Tag: "1.0.0", SHA256: hex.EncodeToString(sum[:])}
	if r := checkProvenance([]source{good}, []file{f}); len(r.violations) != 0 {
		t.Fatalf("good provenance: %q", r.violations)
	}
	bad := good
	bad.SHA256 = strings.Repeat("0", 64)
	wantViolation(t, checkProvenance([]source{bad}, []file{f}), "sha256")
	wantViolation(t, checkProvenance([]source{{Writer: "x", Tag: "1.0.0", SHA256: good.SHA256}}, []file{f}), "no file writers/x.json")
	wantViolation(t, checkProvenance([]source{{Writer: "x", Tag: "1.0.0", SHA256: good.SHA256}}, []file{f}), "not listed in sources.json")
	g := fx(t, "w.json", strings.Replace(goodFile, `"writer": "w", "_note"`, `"writer": "z", "_note"`, 1))
	sum = sha256.Sum256(g.raw)
	wantViolation(t, checkProvenance([]source{{Writer: "w", SHA256: hex.EncodeToString(sum[:])}}, []file{g}), "top-level writer")
}

func TestFixtureSourceRefBites(t *testing.T) {
	f := fx(t, "w.json", goodFile)
	sum := sha256.Sum256(f.raw)
	base := source{Writer: "w", SHA256: hex.EncodeToString(sum[:])}
	sha := strings.Repeat("a", 40)
	run := func(tag, commit string) result {
		s := base
		s.Tag, s.Commit = tag, commit
		return checkProvenance([]source{s}, []file{f})
	}
	for name, r := range map[string]result{"tag only": run("1.0.0", ""), "commit only": run("", sha)} {
		if len(r.violations) != 0 {
			t.Errorf("%s: %q", name, r.violations)
		}
	}
	wantViolation(t, run("1.0.0", sha), "both tag and commit are set")
	wantViolation(t, run("", ""), "neither tag nor commit is set")
	for _, bad := range []string{"abc123", strings.Repeat("A", 40), strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("g", 40)} {
		wantViolation(t, run("", bad), "not a 40-character lowercase hex SHA")
	}
}

func TestFixtureCoverageIsStatusAwareAndReadyOnly(t *testing.T) {
	// Stuck declared only at status True, and as a Synced row: neither covers the terminal row.
	onlyTrue := fx(t, "w.json", `{"writer":"w","reasons":[
	 {"reason":"Stuck","type":"Ready","status":"True","writer":"w"},
	 {"reason":"Stuck","type":"Synced","status":"False","writer":"w","clearsBy":"spec"},
	 {"reason":"Rest","type":"Ready","status":"False","writer":"w","clearsBy":"spec"}]}`)
	r := checkCoverage([]file{onlyTrue}, fixtureTables())
	wantViolation(t, r, "terminal row Stuck is covered by no writer row")
	wantViolation(t, r, "deliberate row Rest/Unknown is covered by no writer row")
	// A reason in both tables is two items.
	both := fixtureTables()
	both.deliberateRows = append(both.deliberateRows, statusReason{"Stuck", "False"})
	both.deliberate = func(s, r string) bool { return (s == "Unknown" && r == "Rest") || (s == "False" && r == "Stuck") }
	both.terminal = func(s, r string) bool { return s != "True" && r == "Stuck" }
	if got := checkCoverage([]file{fx(t, "w.json", goodFile)}, both).inspected; got != 3 {
		t.Errorf("inspected %d coverage items, want 3", got)
	}
	// A Synced row outside the tables is not held against them.
	synced := fx(t, "w.json", `{"writer":"w","reasons":[
	 {"reason":"Whatever","type":"Synced","status":"False","writer":"w","clearsBy":"spec"},
	 {"reason":"Stuck","type":"Ready","status":"False","writer":"w","clearsBy":"spec"}]}`)
	c := checkConsistency(synced, fixtureTables())
	if len(c.violations) != 0 || c.inspected != 1 || c.skipped != 1 {
		t.Errorf("synced row: inspected %d skipped %d violations %q", c.inspected, c.skipped, c.violations)
	}
}
