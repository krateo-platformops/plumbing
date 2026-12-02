package eventrecorder

import (
	"fmt"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/runtime"
	record "k8s.io/client-go/tools/events"
)

// EventsAPINoteLimit is the largest note, in BYTES, the apiserver accepts on an events.k8s.io/v1 Event.
//
// The rule is k8s.io/kubernetes pkg/apis/core/validation/events.go: legacyValidateEvent rejects
// len(event.Message) > NoteLengthLimit (1024, line 184) in the branch for an Event with EventTime set,
// which is every Event written by k8s.io/client-go/tools/events. client-go then logs "Server rejected
// event (will not retry!)" and the Event is lost. A legacy core/v1 Event (k8s.io/client-go/tools/record)
// has no EventTime, takes the other branch, and its message is not validated: a recorder of that kind
// needs no cap. Measured on a real apiserver (v1.36.0): a 1025-byte note is rejected, so is a 1025-byte
// note of 513 runes, and a 1024-byte note is stored.
const EventsAPINoteLimit = 1024

// TruncateNote returns s unchanged when len(s) <= limit. Otherwise it returns a prefix of s, cut on a UTF-8
// boundary, followed by a marker that names the original size, so the result is at most limit BYTES.
// When limit is too small to hold the marker it returns a bare prefix cut on a UTF-8 boundary.
// A limit <= 0 means no cap.
func TruncateNote(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	marker := fmt.Sprintf("… (truncated, %d bytes in total)", len(s))
	keep := limit - len(marker)
	if keep <= 0 {
		marker, keep = "", limit
	}
	// s[keep] is the first byte dropped; a continuation byte there means keep splits a rune.
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + marker
}

type cappedRecorder struct {
	record.EventRecorder
	limit int
}

// CapNotes wraps r so that every note it records is at most limit bytes. A limit <= 0 returns r unchanged.
// A note that fits is passed through byte-for-byte, format and arguments included.
func CapNotes(r record.EventRecorder, limit int) record.EventRecorder {
	if r == nil || limit <= 0 {
		return r
	}
	return &cappedRecorder{EventRecorder: r, limit: limit}
}

// Eventf formats the note the way the recorder would, and only when the result is over the cap does it
// replace the note with the truncated text, passed as the argument of a constant "%s" so a "%" in it is
// not expanded a second time.
func (c *cappedRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...interface{}) {
	msg := fmt.Sprintf(note, args...)
	if len(msg) <= c.limit {
		c.EventRecorder.Eventf(regarding, related, eventtype, reason, action, note, args...)
		return
	}
	c.EventRecorder.Eventf(regarding, related, eventtype, reason, action, "%s", TruncateNote(msg, c.limit))
}
