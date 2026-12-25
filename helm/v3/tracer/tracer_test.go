package tracer

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The log line has exactly its fields, on the logger and on the writer, and both
// bodies arrive whole.
func TestTracerLogLine(t *testing.T) {
	const marker = "zz-marker"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != "request "+marker {
			t.Errorf("the server got %q", b)
		}
		w.Header().Set("X-Extra", marker)
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, "response "+marker)
	}))
	defer srv.Close()

	var logs, out bytes.Buffer
	tr := NewTracer(context.Background(), true).WithRoundTripper(http.DefaultTransport).WithWriter(&out).
		WithLogger(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	const path = "/apis/apps/v1/namespaces/demo/deployments/web"
	req, _ := http.NewRequest(http.MethodPatch, srv.URL+path+"?q="+marker, strings.NewReader("request "+marker))
	req.Header.Set("Authorization", "Bearer "+marker)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "response "+marker {
		t.Errorf("the caller got %q", b)
	}
	for name, got := range map[string]string{"log": logs.String(), "writer": out.String()} {
		if strings.Contains(got, marker) {
			t.Errorf("%s holds more than metadata: %s", name, got)
		}
		for _, want := range []string{http.MethodPatch, path, "409"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %q: %s", name, want, got)
			}
		}
	}
	want := Resource{Group: "apps", Version: "v1", Resource: "deployments", Namespace: "demo", Name: "web"}
	if rs := tr.GetResources(); len(rs) != 1 || rs[0] != want {
		t.Errorf("resources = %+v", rs)
	}
}

// Without verbose nothing is logged, and the resources are collected all the same.
func TestTracerQuiet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	var out bytes.Buffer
	tr := NewTracer(context.Background(), false).WithRoundTripper(http.DefaultTransport).WithWriter(&out)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/namespaces/demo/configmaps/c", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if out.Len() != 0 || len(tr.GetResources()) != 1 {
		t.Errorf("out %q, resources %+v", out.String(), tr.GetResources())
	}
}
