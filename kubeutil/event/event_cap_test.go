package event

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
)

// core-provider#793: APIRecorder passes the message as the argument of a constant "%s", so the cap has to
// act on the FORMATTED note. Through the same Sprintf-applying fake as event_format_test.go: a 1024-byte
// message arrives byte-identical, a 1025-byte one arrives at most 1024 bytes with the marker inside.
func TestAPIRecorder_ThroughCapNotes(t *testing.T) {
	rec := &sprintfRecorder{}
	r := NewAPIRecorder(eventrecorder.CapNotes(rec, eventrecorder.EventsAPINoteLimit))

	exact := strings.Repeat("a", 1024)
	r.Event(&mockObject{}, Normal("R", "A", exact))
	over := strings.Repeat("é", 512) + "a" // 1025 bytes, 513 runes
	r.Event(&mockObject{}, Normal("R", "A", over))
	pct := strings.Repeat("100%s ", 400)
	r.Event(&mockObject{}, Normal("R", "A", pct))

	if len(rec.got) != 3 || rec.got[0] != exact {
		t.Fatalf("the 1024-byte message must arrive byte-identical, got %d messages", len(rec.got))
	}
	for i, g := range rec.got[1:] {
		if len(g) > 1024 || !utf8.ValidString(g) || !strings.Contains(g, "truncated, ") {
			t.Fatalf("over-cap message %d: %d bytes valid=%v", i, len(g), utf8.ValidString(g))
		}
	}
	if !strings.HasPrefix(rec.got[2], "100%s 100%s") {
		t.Fatalf("a percent sign in the message was expanded: %q", rec.got[2][:30])
	}
}
