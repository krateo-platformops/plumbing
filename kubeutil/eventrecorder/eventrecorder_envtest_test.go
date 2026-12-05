//go:build envtest

// core-provider#793 against a REAL apiserver: it refuses an events.k8s.io/v1 Event whose note is over
// 1024 bytes (k8s.io/kubernetes pkg/apis/core/validation/events.go:184, inside the EventTime branch), and
// client-go logs "Server rejected event (will not retry!)". Create's recorder is capped, so the Event is
// stored; the same recorder WITHOUT the cap (the control) is refused; a legacy core/v1 recorder is never
// validated and stores the note untouched.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./kubeutil/eventrecorder/ -run Envtest -v
package eventrecorder

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	record "k8s.io/client-go/tools/events"
	legacyrecord "k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (c *logSink) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, prefix+" "+args)
	}, funcr.Options{Verbosity: 5})
}

func (c *logSink) rejections() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, l := range c.lines {
		if strings.Contains(l, "Server rejected event") {
			n++
		}
	}
	return n
}

func storedMessages(t *testing.T, kube kubernetes.Interface, reason string) []string {
	t.Helper()
	evs, err := kube.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs.Items {
		if e.Reason == reason {
			out = append(out, e.Message)
		}
	}
	return out
}

// settle waits until the Event is stored or refused (a log line), then lets the pipeline finish.
func settle(t *testing.T, kube kubernetes.Interface, reason string, sink *logSink) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if len(storedMessages(t, kube, reason)) > 0 || sink.rejections() > 0 {
			break
		}
	}
	time.Sleep(1500 * time.Millisecond)
}

func TestEnvtest_CreateStoresLongNotes_UncappedControlIsRefused(t *testing.T) {
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = env.Stop() }()
	kube := kubernetes.NewForConfigOrDie(cfg)
	v, _ := kube.Discovery().ServerVersion()
	t.Logf("apiserver version envtest ran: %s", v.GitVersion)

	newObj := func() *corev1.ConfigMap {
		cm, err := kube.CoreV1().ConfigMaps("default").Create(context.Background(),
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "o-"}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return cm
	}
	ctxWith := func(s *logSink) context.Context {
		ctx, cancel := context.WithCancel(klog.NewContext(context.Background(), s.logger()))
		t.Cleanup(cancel)
		return ctx
	}

	cases := []struct{ name, note string }{
		{"1024 ascii", strings.Repeat("a", 1024)},
		{"1025 ascii", strings.Repeat("a", 1025)},
		{"1025 bytes, 513 runes", strings.Repeat("é", 512) + "a"},
		{"9800 mixed", strings.Repeat("ab€é", 1400)},
	}

	for i, c := range cases {
		// Capped: Create and CreateWithThrottle.
		for _, throttled := range []bool{false, true} {
			sink := &logSink{}
			create := Create
			label := "Create"
			if throttled {
				create, label = CreateWithThrottle, "CreateWithThrottle"
			}
			rec, err := create(ctxWith(sink), cfg, "envtest-793", nil)
			if err != nil {
				t.Fatal(err)
			}
			reason := "Capped" + string(rune('A'+i)) + map[bool]string{false: "Plain", true: "Throttled"}[throttled]
			rec.Eventf(newObj(), nil, corev1.EventTypeWarning, reason, "Act", "%s", c.note)
			settle(t, kube, reason, sink)
			got := storedMessages(t, kube, reason)
			if len(got) != 1 || len(got[0]) > 1024 || !utf8.ValidString(got[0]) || sink.rejections() != 0 {
				t.Errorf("%s/%s: stored=%d rejections=%d", label, c.name, len(got), sink.rejections())
				continue
			}
			if len(c.note) <= 1024 && got[0] != c.note {
				t.Errorf("%s/%s: a note that fits was changed", label, c.name)
			}
			t.Logf("MEASURE capped %-18s %-24s noteBytes=%d storedBytes=%d rejectedLogLines=%d", label, c.name, len(c.note), len(got[0]), sink.rejections())
		}

		// Control: the same recorder written WITHOUT the cap.
		sink := &logSink{}
		ctx := ctxWith(sink)
		b := record.NewBroadcaster(&record.EventSinkImpl{Interface: kubernetes.NewForConfigOrDie(cfg).EventsV1()})
		if err := b.StartRecordingToSinkWithContext(ctx); err != nil {
			t.Fatal(err)
		}
		raw := b.NewRecorder(scheme.Scheme, "envtest-793-raw")
		reason := "Raw" + string(rune('A'+i))
		raw.Eventf(newObj(), nil, corev1.EventTypeWarning, reason, "Act", "%s", c.note)
		settle(t, kube, reason, sink)
		got := storedMessages(t, kube, reason)
		wantStored := len(c.note) <= 1024
		if (len(got) == 1) != wantStored || (sink.rejections() == 0) != wantStored {
			t.Errorf("control %s: stored=%d rejections=%d, want stored=%v", c.name, len(got), sink.rejections(), wantStored)
		}
		t.Logf("MEASURE control uncapped        %-24s noteBytes=%d stored=%d rejectedLogLines=%d", c.name, len(c.note), len(got), sink.rejections())
		b.Shutdown()

		// Legacy core/v1 recorder: no EventTime, message not validated; plumbing leaves it alone.
		lsink := &logSink{}
		lctx := ctxWith(lsink)
		lb := legacyrecord.NewBroadcaster(legacyrecord.WithContext(lctx))
		lb.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kube.CoreV1().Events("")})
		lrec := lb.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "envtest-793-legacy"})
		lreason := "Legacy" + string(rune('A'+i))
		lrec.Event(newObj(), corev1.EventTypeWarning, lreason, c.note)
		settle(t, kube, lreason, lsink)
		lgot := storedMessages(t, kube, lreason)
		if len(lgot) != 1 || lgot[0] != c.note || lsink.rejections() != 0 {
			t.Errorf("legacy %s: stored=%d rejections=%d", c.name, len(lgot), lsink.rejections())
		}
		lb.Shutdown()
	}
}
