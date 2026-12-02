package getter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func statusServer(code int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
	}))
}

func TestHTTPStatusError_ThroughGet(t *testing.T) {
	for _, code := range []int{503, 404, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := statusServer(code)
			defer srv.Close()
			// tgz path: fetch of the chart; repo path: fetch of index.yaml.
			for name, uri := range map[string]string{"tgz": srv.URL + "/c-1.0.0.tgz", "index": srv.URL} {
				_, _, err := Get(context.Background(), uri, WithRepo("c"), WithVersion("1.0.0"))
				var se *HTTPStatusError
				if !errors.As(err, &se) {
					t.Fatalf("%s: errors.As found no *HTTPStatusError in %v", name, err)
				}
				if se.StatusCode != code {
					t.Errorf("%s: StatusCode = %d, want %d", name, se.StatusCode, code)
				}
				// Get wraps once more with %w; the error is not the outermost value.
				if err == error(se) {
					t.Errorf("%s: expected a wrapping layer", name)
				}
			}
		})
	}
}

func TestHTTPStatusError_MessageUnchanged(t *testing.T) {
	srv := statusServer(503)
	defer srv.Close()
	_, err := fetch(context.Background(), GetOptions{URI: srv.URL + "/x"})
	want := "failed to fetch " + srv.URL + "/x : 503 Service Unavailable"
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestHTTPStatusError_RedirectReportsFinalStatus(t *testing.T) {
	final := statusServer(503)
	defer final.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL+"/z", http.StatusFound)
	}))
	defer redir.Close()
	_, err := fetch(context.Background(), GetOptions{URI: redir.URL + "/a"})
	var se *HTTPStatusError
	if !errors.As(err, &se) || se.StatusCode != 503 {
		t.Fatalf("want 503 HTTPStatusError, got %v", err)
	}
}

func TestHTTPStatusError_URLHasNoUserinfo(t *testing.T) {
	srv := statusServer(404)
	defer srv.Close()
	uri := strings.Replace(srv.URL, "http://", "http://alice:s3cret@", 1) + "/x"
	_, err := fetch(context.Background(), GetOptions{URI: uri})
	var se *HTTPStatusError
	if !errors.As(err, &se) {
		t.Fatalf("no HTTPStatusError: %v", err)
	}
	if strings.Contains(se.URL, "alice") || strings.Contains(se.URL, "s3cret") || strings.Contains(se.URL, "@") {
		t.Errorf("URL carries userinfo: %q", se.URL)
	}
	if se.URL != srv.URL+"/x" {
		t.Errorf("URL = %q, want %q", se.URL, srv.URL+"/x")
	}
}

func TestHTTPStatusError_OKStillReturnsContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }))
	defer srv.Close()
	r, err := fetch(context.Background(), GetOptions{URI: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	if string(b) != "hello" {
		t.Errorf("body = %q", b)
	}
}

func TestHTTPStatusError_MessageHasNoUserinfo(t *testing.T) {
	srv := statusServer(404)
	defer srv.Close()
	uri := strings.Replace(srv.URL, "http://", "http://alice:s3cret@", 1) + "/x"
	_, err := fetch(context.Background(), GetOptions{URI: uri})
	if err == nil {
		t.Fatal("expected error")
	}
	for _, bad := range []string{"alice", "s3cret", "@"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("message %q contains %q", err.Error(), bad)
		}
	}
	if want := "failed to fetch " + srv.URL + "/x : 404 Not Found"; err.Error() != want {
		t.Errorf("got %q, want %q", err.Error(), want)
	}
}
