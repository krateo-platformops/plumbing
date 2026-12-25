package tracer

import (
	"bytes"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type answer struct{}

func (answer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{Status: "200 OK", Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

// Helm sends the objects of one kind at the same time. Run it with the race detector.
func TestRequestsAtTheSameTime(t *testing.T) {
	const n = 50
	var out bytes.Buffer
	tr := NewTracer(t.Context(), true).WithWriter(&out).WithRoundTripper(answer{})
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPatch, "http://x/api/v1/namespaces/ns/secrets/s", strings.NewReader("body"))
			if _, err := tr.RoundTrip(req); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := len(tr.GetResources()); got != n {
		t.Errorf("%d requests recorded, want %d", got, n)
	}
	entry := regexp.MustCompile(`^PATCH /api/v1/namespaces/ns/secrets/s 200 OK \(\d+ ms\)$`)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != n {
		t.Errorf("%d lines written, want %d", len(lines), n)
	}
	for _, l := range lines {
		if !entry.MatchString(l) {
			t.Fatalf("the written lines are mixed up: %q", l)
		}
	}
}
