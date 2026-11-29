package event

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
)

// sprintfRecorder captures the final message exactly as client-go's
// tools/events recorder builds it: fmt.Sprintf(note, args...).
type sprintfRecorder struct{ got []string }

func (s *sprintfRecorder) Eventf(_ runtime.Object, _ runtime.Object, _, _, _, note string, args ...interface{}) {
	s.got = append(s.got, fmt.Sprintf(note, args...))
}

func percentMessages() []string {
	return []string{"%s", "%d", "%%", "100%", "%", "%s %d %!", "a %s b %d c %% d 100% %!x %-", "key %v at spec.a%b"}
}

func TestAPIRecorder_MessageIsNotAFormat(t *testing.T) {
	for _, m := range percentMessages() {
		rec := &sprintfRecorder{}
		NewAPIRecorder(rec).Event(&mockObject{}, Normal("R", "A", m))
		if len(rec.got) != 1 || rec.got[0] != m {
			t.Errorf("message %q reached the recorder as %q", m, rec.got)
		}
	}
}

func TestAPIRecorder_1024ByteMessageWithPercentStays1024(t *testing.T) {
	m := strings.Repeat("%s", 511) + "ab"
	if len(m) != 1024 {
		t.Fatalf("setup: len=%d", len(m))
	}
	rec := &sprintfRecorder{}
	NewAPIRecorder(rec).Event(&mockObject{}, Normal("R", "A", m))
	if len(rec.got) != 1 || len(rec.got[0]) != 1024 || rec.got[0] != m {
		t.Fatalf("got %q, want the 1024-byte message byte-identical", rec.got)
	}
}

func TestAPIRecorder_ThroughThrottledRecorderStillDedupes(t *testing.T) {
	inner := &sprintfRecorder{}
	r := NewAPIRecorder(eventrecorder.NewStateAwareRecorder(inner))
	obj := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "ns", UID: "u1"}}
	for i := 0; i < 3; i++ {
		r.Event(obj, Normal("R", "A", "100% %s done"))
	}
	if len(inner.got) != 1 || inner.got[0] != "100% %s done" {
		t.Fatalf("want one byte-identical event, got %q", inner.got)
	}
	r.Event(obj, Normal("R", "A", "100% %d other"))
	if len(inner.got) != 2 || inner.got[1] != "100% %d other" {
		t.Fatalf("changed message must publish, got %q", inner.got)
	}
}
