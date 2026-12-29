package request

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/krateo-platformops/plumbing/endpoints"
	"github.com/krateo-platformops/plumbing/http/response"
)

func TestDo_ErrorDetails(t *testing.T) {
	const head = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"m","reason":"NotFound","code":404`
	for _, c := range []struct {
		name string
		body string
		want *response.StatusDetails
	}{
		{"only name, group and kind", head + `,"details":{"name":"x","group":"g.example.org","kind":"things","uid":"0000-1111","causes":[{"reason":"r","message":"m","field":"f"}],"retryAfterSeconds":3}}`,
			&response.StatusDetails{Name: "x", Group: "g.example.org", Kind: "things"}},
		{"a kind alone", head + `,"details":{"kind":"things"}}`, &response.StatusDetails{Kind: "things"}},
		{"none of the three", head + `,"details":{"uid":"0000-1111","retryAfterSeconds":3}}`, nil},
		{"empty", head + `,"details":{}}`, nil},
		{"null", head + `,"details":null}`, nil},
		{"absent", head + `}`, nil},
		{"a string", head + `,"details":"see the log"}`, nil},
		{"an array", head + `,"details":[1,2]}`, nil},
		{"a name that is no string", head + `,"details":{"name":1,"kind":"things"}}`, nil},
		{"causes that don't decode", head + `,"details":{"name":"x","causes":"y"}}`, nil},
		{"not a Status", `{"error":"boom","details":{"name":"x"}}`, nil},
		{"not JSON", `404 page not found`, nil},
		{"over the size limit", head + `,"details":{"name":"` + strings.Repeat("x", maxUnstructuredResponseTextBytes) + `"}}`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			do := func(details bool) *response.Status {
				return Do(context.Background(), RequestOptions{Endpoint: &endpoints.Endpoint{ServerURL: srv.URL}, ErrorDetails: details})
			}

			without, with := do(false), do(true)
			if without.Details != nil {
				t.Errorf("without the option: %+v", without.Details)
			}
			if !reflect.DeepEqual(with.Details, c.want) {
				t.Errorf("got %+v, want %+v", with.Details, c.want)
			}
			// The option changes nothing else.
			with.Details = nil
			if !reflect.DeepEqual(with, without) {
				t.Errorf("with the option %+v, without %+v", with, without)
			}
		})
	}
}
