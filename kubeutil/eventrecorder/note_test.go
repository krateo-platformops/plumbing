package eventrecorder

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// sprintfRecorder applies the format the way client-go's events recorder does (fmt.Sprintf(note, args...)),
// and keeps the format and the arguments too, so a test can tell "passed through" from "rewritten".
type sprintfRecorder struct {
	notes   []string
	formats []string
	args    [][]interface{}
}

func (s *sprintfRecorder) Eventf(_ runtime.Object, _ runtime.Object, _, _, _, note string, args ...interface{}) {
	s.formats = append(s.formats, note)
	s.args = append(s.args, args)
	s.notes = append(s.notes, fmt.Sprintf(note, args...))
}

// runeOfLen returns a rune that is n bytes long in UTF-8.
func runeOfLen(n int) string {
	return map[int]string{1: "a", 2: "é", 3: "€", 4: "😀"}[n]
}

func TestTruncateNote_ByteExactBoundaries(t *testing.T) {
	const limit = EventsAPINoteLimit
	if limit != 1024 {
		t.Fatalf("EventsAPINoteLimit is %d, the apiserver's NoteLengthLimit is 1024", limit)
	}
	for _, w := range []int{1, 2, 3, 4} {
		unit := runeOfLen(w)
		for _, n := range []int{limit - 1, limit, limit + 1, limit + 2, limit + 3, limit + 4, 5000, 100000} {
			// n bytes (or the nearest below that is a whole number of runes), plus ASCII padding to hit n exactly.
			s := strings.Repeat(unit, n/w) + strings.Repeat("a", n%w)
			if len(s) != n {
				t.Fatalf("setup: %d != %d", len(s), n)
			}
			got := TruncateNote(s, limit)
			if len(got) > limit {
				t.Fatalf("w=%d n=%d: %d bytes", w, n, len(got))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("w=%d n=%d: not valid UTF-8", w, n)
			}
			if n <= limit {
				if got != s {
					t.Fatalf("w=%d n=%d: a note that fits was changed", w, n)
				}
				continue
			}
			marker := fmt.Sprintf("… (truncated, %d bytes in total)", n)
			if !strings.HasSuffix(got, marker) {
				t.Fatalf("w=%d n=%d: no marker inside the cap: ...%q", w, n, got[len(got)-40:])
			}
			head := strings.TrimSuffix(got, marker)
			if !strings.HasPrefix(s, head) {
				t.Fatalf("w=%d n=%d: head is not a prefix", w, n)
			}
			if len(got) < limit-(w-1) {
				t.Fatalf("w=%d n=%d: cut more than one rune short of the cap (%d bytes)", w, n, len(got))
			}
		}
	}
}

// 1024 passes byte-identical, 1025 does not.
func TestTruncateNote_1024IdenticalAnd1025Cut(t *testing.T) {
	s1024 := strings.Repeat("a", 1024)
	if TruncateNote(s1024, EventsAPINoteLimit) != s1024 {
		t.Fatal("1024 bytes must pass byte-identical")
	}
	got := TruncateNote(s1024+"a", EventsAPINoteLimit)
	if len(got) > 1024 || !strings.Contains(got, "truncated, 1025 bytes in total") {
		t.Fatalf("1025 bytes: got %d bytes %q", len(got), got[len(got)-50:])
	}
}

// The head budget is not on a rune boundary, so the cut falls inside a rune and must move back to its start.
func TestTruncateNote_RuneStraddlesTheCut(t *testing.T) {
	straddled := 0
	for _, w := range []int{2, 3, 4} {
		// Leading ASCII bytes shift every rune off the aligned offsets, so the cut is inside a rune
		// whatever the head budget's residue is.
		for _, lead := range []string{"", "x", "xx", "xxx"} {
			s := lead + strings.Repeat(runeOfLen(w), 2000)
			marker := fmt.Sprintf("… (truncated, %d bytes in total)", len(s))
			budget := EventsAPINoteLimit - len(marker)
			wantHead := len(lead) + (budget-len(lead))/w*w
			got := TruncateNote(s, EventsAPINoteLimit)
			head := strings.TrimSuffix(got, marker)
			if len(head) != wantHead || !utf8.ValidString(got) || len(got) > EventsAPINoteLimit {
				t.Fatalf("w=%d lead=%q: head %d bytes, want %d, valid=%v", w, lead, len(head), wantHead, utf8.ValidString(got))
			}
			if (budget-len(lead))%w != 0 {
				straddled++
			}
		}
	}
	if straddled == 0 {
		t.Fatal("no input put the cut inside a rune: the test proves nothing")
	}
}

func TestTruncateNote_TinyCapAndNoCap(t *testing.T) {
	got := TruncateNote(strings.Repeat("€", 50), 10)
	if len(got) != 9 || !utf8.ValidString(got) || strings.Contains(got, "truncated") {
		t.Fatalf("got %q", got)
	}
	if TruncateNote("abc", 0) != "abc" || TruncateNote("abc", -1) != "abc" {
		t.Fatal("limit <= 0 means no cap")
	}
}

func TestCapNotes_FittingNotePassesByteForByteFormatAndArgsIncluded(t *testing.T) {
	s := &sprintfRecorder{}
	r := CapNotes(s, EventsAPINoteLimit)
	r.Eventf(nil, nil, "Warning", "R", "A", "100%% of %s", "x")
	exact := strings.Repeat("a", 1024)
	r.Eventf(nil, nil, "Warning", "R", "A", "%s", exact)
	if s.formats[0] != "100%% of %s" || len(s.args[0]) != 1 || s.notes[0] != "100% of x" {
		t.Fatalf("a fitting note was rewritten: %q %v", s.formats[0], s.args[0])
	}
	if s.notes[1] != exact {
		t.Fatalf("a 1024-byte note was changed (%d bytes)", len(s.notes[1]))
	}
	if CapNotes(s, 0) != s {
		t.Fatal("limit 0 must return the recorder unchanged")
	}
}

// The cap applies to the FORMATTED note, not the format, and a "%" in the text is not expanded twice.
func TestCapNotes_CapsTheFormattedResult(t *testing.T) {
	s := &sprintfRecorder{}
	CapNotes(s, EventsAPINoteLimit).Eventf(nil, nil, "Warning", "R", "A", "failed: %s 100%%", strings.Repeat("é", 600))
	if len(s.notes[0]) > 1024 || !utf8.ValidString(s.notes[0]) || !strings.HasPrefix(s.notes[0], "failed: éé") {
		t.Fatalf("got %d bytes", len(s.notes[0]))
	}
	s2 := &sprintfRecorder{}
	CapNotes(s2, 200).Eventf(nil, nil, "Warning", "R", "A", "%s", strings.Repeat("100%s ", 100))
	if !strings.HasPrefix(s2.notes[0], "100%s 100%s") {
		t.Fatalf("a percent sign in the text was expanded: %q", s2.notes[0])
	}
}

func publishedThroughThrottle(msgs ...string) []string {
	inner := &sprintfRecorder{}
	r := throttleCapped(inner, defaultMaxSilence)
	obj := &corev1.ConfigMap{}
	obj.Name, obj.Namespace, obj.UID = "x", "ns", "u1"
	for _, m := range msgs {
		r.Eventf(obj, nil, "Warning", "R", "A", "%s", m)
	}
	return inner.notes
}

// The throttle dedupes on the CAPPED text, which is what is stored and shown. Two long notes that differ
// only after the cap AND have the same total length produce the same capped text (the marker names only
// the length), so they dedupe together; a different total length changes the marker, so they do not.
func TestThrottle_DedupesOnTheCappedNote(t *testing.T) {
	base := strings.Repeat("a", 1500)
	sameLen := strings.Repeat("a", 1400) + strings.Repeat("b", 100) // differs after byte 1024, length 1500
	diffLen := strings.Repeat("a", 1501)

	if got := publishedThroughThrottle(base, sameLen); len(got) != 1 {
		t.Fatalf("same capped text, same length: %d published, want 1", len(got))
	}
	got := publishedThroughThrottle(base, diffLen)
	if len(got) != 2 {
		t.Fatalf("different total length, so a different marker: %d published, want 2", len(got))
	}
	for _, g := range got {
		if len(g) > 1024 {
			t.Fatalf("published %d bytes", len(g))
		}
	}
	// A change inside the first 1024 bytes always publishes.
	changed := "b" + base[1:]
	if got := publishedThroughThrottle(base, changed); len(got) != 2 {
		t.Fatalf("a change inside the cap: %d published, want 2", len(got))
	}
}

// A legacy core/v1 recorder (k8s.io/client-go/tools/record) is not capped: the apiserver does not validate
// a legacy Event's message, and nothing in this package wraps it. A >1024-byte message reaches it intact.
func TestLegacyRecorderIsNotCapped(t *testing.T) {
	fr := record.NewFakeRecorder(1)
	msg := strings.Repeat("é", 700)
	fr.Eventf(&corev1.ConfigMap{}, corev1.EventTypeWarning, "R", "%s", msg)
	got := <-fr.Events
	if !strings.HasSuffix(got, msg) || len(msg) != 1400 {
		t.Fatalf("legacy recorder altered the message: %d bytes", len(got))
	}
}
