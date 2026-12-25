package tracer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type Resource struct {
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// Tracer implements http.RoundTripper. It collects the resource each request
// names (GetResources) and, when verbose, logs one line per request: method,
// host, path, content type, status and duration, to the logger at DEBUG and,
// when one is set, to the writer.
//
// Requests run at the same time: Helm sends the objects of one kind together.
type Tracer struct {
	http.RoundTripper
	mu        sync.Mutex // resources and writer
	resources []Resource
	verbose   bool
	context   context.Context
	writer    io.Writer
	logger    *slog.Logger
}

func NewTracer(ctx context.Context, verbose bool) *Tracer {
	return &Tracer{
		verbose: verbose,
		context: ctx,
	}
}

func (t *Tracer) WithRoundTripper(rt http.RoundTripper) *Tracer {
	t.RoundTripper = rt
	return t
}

func (t *Tracer) WithWriter(w io.Writer) *Tracer {
	t.writer = w
	return t
}

// WithLogger sets a custom slog.Logger for structured request logs.
// When unset, the tracer falls back to slog.Default().
func (t *Tracer) WithLogger(l *slog.Logger) *Tracer {
	t.logger = l
	return t
}

func (t *Tracer) GetResources() []Resource {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.resources)
}

func (t *Tracer) add(r Resource) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resources = append(t.resources, r)
}

// RoundTrip implements the http.RoundTripper interface. The request and the
// response pass through untouched.
func (t *Tracer) RoundTrip(req *http.Request) (resp *http.Response, err error) {

	start := time.Now()
	// Call the nested RoundTripper.
	resp, err = t.RoundTripper.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if true {
		split := strings.Split(req.URL.Path, "/")

		if len(split) > 2 {
			if len(split) == 8 && (split[1] == "apis" || split[1] == "api") && split[4] == "namespaces" {
				t.add(Resource{
					Group:     split[2],
					Version:   split[3],
					Resource:  split[6],
					Namespace: split[5],
					Name:      split[7],
				})
			} else if len(split) == 7 && (split[1] == "apis" || split[1] == "api") && split[3] == "namespaces" {
				t.add(Resource{
					Group:     "",
					Version:   split[2],
					Resource:  split[5],
					Namespace: split[4],
					Name:      split[6],
				})
			} else if len(split) == 6 && (split[1] == "apis" || split[1] == "api") {
				t.add(Resource{
					Group:     split[2],
					Version:   split[3],
					Resource:  split[4],
					Namespace: "",
					Name:      split[5],
				})
			} else if len(split) == 5 && (split[1] == "apis" || split[1] == "api") {
				t.add(Resource{
					Group:     "",
					Version:   split[2],
					Resource:  split[3],
					Namespace: "",
					Name:      split[4],
				})
			}
		}

		if t.verbose {
			log := t.logger
			if log == nil {
				log = slog.Default()
			}
			took := time.Since(start)
			log.With(
				"op", "http-tracer",
				"method", req.Method,
				"host", req.URL.Host,
				"path", req.URL.Path,
				"content-type", req.Header.Get("Content-Type"),
				"responseStatus", resp.Status,
				"duration_ms", took.Milliseconds(),
			).DebugContext(t.context, "HTTP Request traced")

			if t.writer != nil {
				t.mu.Lock()
				defer t.mu.Unlock()
				_, _ = fmt.Fprintf(t.writer, "%s %s %s (%d ms)\n", req.Method, req.URL.Path, resp.Status, took.Milliseconds())
			}
		}
	}

	return resp, err
}
