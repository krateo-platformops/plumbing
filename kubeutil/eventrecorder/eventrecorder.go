package eventrecorder

import (
	"context"
	"fmt"
	"time"

	"github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/plumbing/ptr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	record "k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
)

const throttledRecorderMaxSilenceEnvKey = "EVENTRECORDER_MAX_SILENCE"

// Create returns an events.k8s.io/v1 recorder (k8s.io/client-go/tools/events) whose notes are capped at
// EventsAPINoteLimit bytes: the apiserver refuses a longer note and the Event would be lost (see note.go).
// A note that fits is recorded unchanged. CreateWithThrottle builds on it, so it is capped too.
func Create(ctx context.Context, rc *rest.Config, recorderName string, logger *klog.Logger) (record.EventRecorder, error) {
	if rc == nil {
		return nil, fmt.Errorf("rest.Config cannot be nil")
	}

	if recorderName == "" {
		return nil, fmt.Errorf("recorderName cannot be empty")
	}

	clientset, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, err
	}

	// Use the global Kubernetes scheme that includes all standard types
	eventScheme := scheme.Scheme

	eventBroadcaster := record.NewBroadcaster(&record.EventSinkImpl{
		Interface: clientset.EventsV1(),
	})

	eventBroadcaster.StartLogging(ptr.Deref(logger, klog.TODO().V(4)))
	err = eventBroadcaster.StartRecordingToSinkWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return CapNotes(eventBroadcaster.NewRecorder(eventScheme, recorderName), EventsAPINoteLimit), nil
}

// CreateWithThrottle creates a standard Kubernetes EventRecorder and wraps it
// with a state-aware throttling recorder.
//
// Unchanged events are suppressed, but one event is forcibly published after a
// continuous suppression interval to avoid indefinite silence.
//
// The suppression interval is configured through EVENTRECORDER_MAX_SILENCE
// (Go duration format, e.g. "2m", "30s"). If unset or invalid, the default is used.
func CreateWithThrottle(ctx context.Context, rc *rest.Config, recorderName string, logger *klog.Logger) (record.EventRecorder, error) {
	recorder, err := Create(ctx, rc, recorderName, logger)
	if err != nil {
		return nil, err
	}

	maxSilence := env.Duration(throttledRecorderMaxSilenceEnvKey, defaultMaxSilence)
	// The throttle caps the note itself before it hashes it, so two long notes that differ only after the
	// cap compare equal exactly when the capped text (marker included, which names the original length)
	// is equal: the throttle dedupes on what is stored and shown.
	return throttleCapped(recorder, maxSilence), nil
}

// throttleCapped is the throttle CreateWithThrottle returns: it caps the note itself (see noteCap).
func throttleCapped(capped record.EventRecorder, maxSilence time.Duration) *ThrottledRecorder {
	t := NewStateAwareRecorderWithMaxSilence(capped, maxSilence)
	t.noteCap = EventsAPINoteLimit
	return t
}
