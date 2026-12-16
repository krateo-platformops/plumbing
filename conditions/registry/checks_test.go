package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The checks are functions over parsed, in-memory data so that the committed unit tests can feed
// them small bad fixtures and prove each one reports. Each returns its violations (every one names
// the writer file and the row key) and how many items it inspected, so a test over the real files
// can refuse to pass having looked at nothing.

type source struct {
	Writer string `json:"writer"`
	Repo   string `json:"repo"`
	Tag    string `json:"tag,omitempty"`
	Commit string `json:"commit,omitempty"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// file is one writers/<name> file: its bytes and its decoded top level.
type file struct {
	name string
	raw  []byte
	doc  map[string]any
}

type result struct {
	violations []string
	inspected  int
	skipped    int // rows not considered because they are not Ready rows
}

func (r *result) addf(format string, args ...any) {
	r.violations = append(r.violations, fmt.Sprintf(format, args...))
}

func parseFile(name string, raw []byte) (file, error) {
	f := file{name: name, raw: raw}
	if err := json.Unmarshal(raw, &f.doc); err != nil {
		return f, fmt.Errorf("%s: %w", name, err)
	}
	return f, nil
}

func (f file) writer() string { s, _ := f.doc["writer"].(string); return s }

// rows returns the objects of a top-level array key; elements that are not objects are skipped
// here and reported by the shape check.
func (f file) rows(key string) []map[string]any {
	arr, _ := f.doc[key].([]any)
	var out []map[string]any
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func rowKey(m map[string]any) string {
	return str(m, "type") + "/" + str(m, "status") + "/" + str(m, "reason")
}

var (
	allRoutes = []string{"controller", "spec", "metadata", "outside", "deliberate", "undetermined"}
	subRoutes = []string{"controller", "spec", "metadata", "outside"}
)

// checkProvenance: every manifest entry has its file, the file's sha256 and top-level writer match
// the manifest, and no file is missing from the manifest.
func checkProvenance(manifest []source, files []file) result {
	var r result
	byName := map[string]file{}
	for _, f := range files {
		byName[f.name] = f
	}
	listed := map[string]bool{}
	for _, s := range manifest {
		r.inspected++
		name := s.Writer + ".json"
		listed[name] = true
		f, ok := byName[name]
		if !ok {
			r.addf("sources.json %s: no file writers/%s", s.Writer, name)
			continue
		}
		checkRef(&r, s)
		sum := sha256.Sum256(f.raw)
		if got := hex.EncodeToString(sum[:]); got != s.SHA256 {
			r.addf("%s: sha256 is %s, sources.json records %s", name, got, s.SHA256)
		}
		if f.writer() != s.Writer {
			r.addf("%s: top-level writer is %q, sources.json says %q", name, f.writer(), s.Writer)
		}
	}
	for _, f := range files {
		if !listed[f.name] {
			r.addf("%s: not listed in sources.json", f.name)
		}
	}
	return r
}

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// checkRef: exactly one of tag and commit is set, and a commit is a full 40-character lowercase hex SHA.
func checkRef(r *result, s source) {
	switch {
	case s.Tag != "" && s.Commit != "":
		r.addf("sources.json %s: both tag and commit are set, want exactly one", s.Writer)
	case s.Tag == "" && s.Commit == "":
		r.addf("sources.json %s: neither tag nor commit is set, want exactly one", s.Writer)
	case s.Commit != "" && !commitRe.MatchString(s.Commit):
		r.addf("sources.json %s: commit %q is not a 40-character lowercase hex SHA", s.Writer, s.Commit)
	}
}

// undeterminedRows returns the undetermined rows of reasons and _nonReadyRows, by "<type>/<reason>".
func undeterminedRows(f file) map[string]int {
	out := map[string]int{}
	for _, k := range []string{"reasons", "_nonReadyRows"} {
		for _, m := range f.rows(k) {
			if str(m, "clearsBy") == "undetermined" {
				out[str(m, "type")+"/"+str(m, "reason")]++
			}
		}
	}
	return out
}

// checkShape: schema v1 plus the 2026-12-06 amendments.
func checkShape(f file) result {
	var r result
	for k := range f.doc {
		if k != "schemaVersion" && k != "writer" && k != "reasons" && !strings.HasPrefix(k, "_") {
			r.addf("%s: unexpected top-level key %q", f.name, k)
		}
	}
	for _, k := range []string{"schemaVersion", "writer", "reasons"} {
		if _, ok := f.doc[k]; !ok {
			r.addf("%s: missing top-level key %q", f.name, k)
		}
	}
	if v, _ := f.doc["schemaVersion"].(float64); v != 1 {
		r.addf("%s: schemaVersion is %v, want 1", f.name, f.doc["schemaVersion"])
	}
	arr, _ := f.doc["reasons"].([]any)
	seen := map[string]bool{}
	for i, e := range arr {
		r.inspected++
		m, ok := e.(map[string]any)
		if !ok {
			r.addf("%s reasons[%d]: not an object", f.name, i)
			continue
		}
		key := rowKey(m)
		if !isReady(m) {
			r.addf("%s %s: type %q in reasons; reasons holds only Ready rows (schema v1), put it in _nonReadyRows", f.name, key, str(m, "type"))
		}
		want := []string{"clearsBy", "reason", "status", "type", "writer"}
		if str(m, "status") == "True" {
			want = []string{"reason", "status", "type", "writer"}
		}
		var got []string
		for k, v := range m {
			got = append(got, k)
			if _, isStr := v.(string); !isStr {
				r.addf("%s %s: %q is not a string", f.name, key, k)
			}
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			r.addf("%s %s: keys are %v, want exactly %v (clearsBy only when status is not True)", f.name, key, got, want)
		}
		if c, has := m["clearsBy"]; has && !slices.Contains(allRoutes, fmt.Sprint(c)) {
			r.addf("%s %s: clearsBy %v is not one of %v", f.name, key, c, allRoutes)
		}
		if str(m, "writer") != f.writer() {
			r.addf("%s %s: row writer %q is not the file's writer %q", f.name, key, str(m, "writer"), f.writer())
		}
		if seen[key] {
			r.addf("%s %s: duplicate (type, status, reason)", f.name, key)
		}
		seen[key] = true
	}

	und := map[string]any{}
	if raw, has := f.doc["_undetermined"]; has {
		var ok bool
		if und, ok = raw.(map[string]any); !ok {
			r.addf("%s: _undetermined is not an object", f.name)
			und = map[string]any{}
		}
	}
	for key, v := range und {
		r.inspected++
		e, ok := v.(map[string]any)
		if !ok {
			r.addf("%s _undetermined[%s]: not an object", f.name, key)
			continue
		}
		var keys []string
		for k := range e {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !slices.Equal(keys, []string{"routes", "why"}) {
			r.addf("%s _undetermined[%s]: keys are %v, want exactly [routes why]", f.name, key, keys)
		}
		if why, _ := e["why"].(string); why == "" {
			r.addf("%s _undetermined[%s]: why is empty or not a string", f.name, key)
		}
		routes, _ := e["routes"].([]any)
		if len(routes) < 2 {
			r.addf("%s _undetermined[%s]: routes has %d entries, want at least 2", f.name, key, len(routes))
		}
		var rs []string
		for _, x := range routes {
			s, _ := x.(string)
			rs = append(rs, s)
			if !slices.Contains(subRoutes, s) {
				r.addf("%s _undetermined[%s]: route %v is not one of %v", f.name, key, x, subRoutes)
			}
		}
		if !sort.StringsAreSorted(rs) {
			r.addf("%s _undetermined[%s]: routes %v are not sorted ascending", f.name, key, rs)
		}
		for i := 1; i < len(rs); i++ {
			if rs[i] == rs[i-1] {
				r.addf("%s _undetermined[%s]: route %q is repeated", f.name, key, rs[i])
			}
		}
	}
	rowsByKey := undeterminedRows(f)
	for key := range und {
		if n := rowsByKey[key]; n != 1 {
			r.addf("%s _undetermined[%s]: matches %d undetermined rows, want exactly 1", f.name, key, n)
		}
	}
	for key := range rowsByKey {
		if _, ok := und[key]; !ok {
			r.addf("%s %s: row has clearsBy undetermined but is not in _undetermined", f.name, key)
		}
	}
	// A row listed in _undetermined must itself say undetermined.
	for _, k := range []string{"reasons", "_nonReadyRows"} {
		for _, m := range f.rows(k) {
			key := str(m, "type") + "/" + str(m, "reason")
			if _, listed := und[key]; listed && str(m, "clearsBy") != "undetermined" && str(m, "status") != "True" {
				r.addf("%s %s: listed in _undetermined but clearsBy is %q", f.name, rowKey(m), str(m, "clearsBy"))
			}
		}
	}
	return r
}

// tables is what the consistency and coverage checks read from the conditions package.
type tables struct {
	terminal   func(status, reason string) bool
	deliberate func(status, reason string) bool
	// terminalRows are the reasons of the terminal table's rows; deliberateRows are the
	// (reason, status) pairs of the deliberate table's rows. They are separate coverage items.
	terminalRows   []string
	deliberateRows []statusReason
	// exempt maps a table reason that no single writer owns to the reason it is exempt.
	exempt map[string]string
}

type statusReason struct{ reason, status string }

// isReady reports whether a row is a Ready-condition row: the conditions tables describe only those.
func isReady(m map[string]any) bool { return str(m, "type") == "Ready" }

// checkConsistency: the file's reasons rows against the conditions tables.
func checkConsistency(f file, t tables) result {
	var r result
	und := map[string]any{}
	if m, ok := f.doc["_undetermined"].(map[string]any); ok {
		und = m
	}
	for _, m := range f.rows("reasons") {
		status, reason, clears := str(m, "status"), str(m, "reason"), str(m, "clearsBy")
		if !isReady(m) {
			r.skipped++
			continue // the conditions tables are Ready-only
		}
		if status == "True" || !slices.Contains(allRoutes, clears) {
			continue // True rows are not in the tables; a bad clearsBy is the shape check's finding
		}
		r.inspected++
		key := rowKey(m)
		ctrl := clears == "controller"
		if clears == "undetermined" {
			if e, ok := und[str(m, "type")+"/"+reason].(map[string]any); ok {
				routes, _ := e["routes"].([]any)
				ctrl = slices.Contains(routes, any("controller"))
			}
		}
		term, delib := t.terminal(status, reason), t.deliberate(status, reason)
		if delib && clears != "deliberate" {
			r.addf("%s %s: deliberate in plumbing's table, clearsBy %s", f.name, key, clears)
		}
		if term && (ctrl || clears == "deliberate") {
			r.addf("%s %s: terminal in plumbing's table, but a controller route or deliberate (clearsBy %s)", f.name, key, clears)
		}
		if !term && !delib && !ctrl {
			r.addf("%s %s: missing from plumbing's tables: no controller route, so a wait would hang on it (clearsBy %s)", f.name, key, clears)
		}
	}
	return r
}

// checkNoDuplicates: one row key per file across writers, one file per writer.
func checkNoDuplicates(files []file) result {
	var r result
	rowFiles := map[string][]string{}
	writerFiles := map[string]map[string]bool{}
	note := func(w, name string) {
		if w == "" {
			return
		}
		if writerFiles[w] == nil {
			writerFiles[w] = map[string]bool{}
		}
		writerFiles[w][name] = true
	}
	for _, f := range files {
		note(f.writer(), f.name)
		keys := map[string]bool{}
		for _, m := range f.rows("reasons") {
			r.inspected++
			note(str(m, "writer"), f.name)
			k := str(m, "writer") + "/" + rowKey(m)
			if !keys[k] {
				rowFiles[k] = append(rowFiles[k], f.name)
			}
			keys[k] = true
		}
	}
	for k, names := range rowFiles {
		if len(names) > 1 {
			sort.Strings(names)
			r.addf("%s %s: the same (writer, type, status, reason) is in %d files: %v", names[0], k, len(names), names)
		}
	}
	for w, set := range writerFiles {
		if len(set) > 1 {
			var names []string
			for n := range set {
				names = append(names, n)
			}
			sort.Strings(names)
			r.addf("%s writer %q: appears in %d files: %v", names[0], w, len(names), names)
		}
	}
	return r
}

// checkCoverage: every row of the conditions tables is covered by a writer row, bar the listed
// exemptions; an exemption a writer declares is stale. A terminal-table row is covered only by a
// writer row of type Ready and status other than True that the table's own predicate calls
// terminal; a deliberate-table row only by a Ready row the deliberate predicate accepts. The two
// tables are separate coverage items, so a reason in both is checked twice.
func checkCoverage(files []file, t tables) result {
	var r result
	declared := map[string]string{} // reason -> a file declaring it, by name, under any type or status
	var ready []map[string]any
	for _, f := range files {
		for _, m := range f.rows("reasons") {
			declared[str(m, "reason")] = f.name
			if !isReady(m) {
				r.skipped++
				continue
			}
			ready = append(ready, m)
		}
	}
	covered := func(pred func(status, reason string) bool, reason, status string) bool {
		for _, m := range ready {
			s := str(m, "status")
			if s != "True" && str(m, "reason") == reason && pred(s, reason) && (status == "" || s == status) {
				return true
			}
		}
		return false
	}
	exemptSeen := map[string]bool{}
	item := func(label, reason string, ok bool) {
		r.inspected++
		if why, exempt := t.exempt[reason]; exempt {
			exemptSeen[reason] = true
			if f, d := declared[reason]; d {
				r.addf("%s %s: exempt (%s) but a writer declares it: stale exemption", f, reason, why)
			}
			return
		}
		if !ok {
			r.addf("conditions tables: %s is covered by no writer row (type Ready, status that the table accepts)", label)
		}
	}
	for _, reason := range t.terminalRows {
		item("terminal row "+reason, reason, covered(t.terminal, reason, ""))
	}
	for _, d := range t.deliberateRows {
		item("deliberate row "+d.reason+"/"+d.status, d.reason, covered(t.deliberate, d.reason, d.status))
	}
	for reason := range t.exempt {
		if !exemptSeen[reason] {
			r.addf("exemption %s is not a reason of the conditions tables: stale exemption", reason)
		}
	}
	return r
}
