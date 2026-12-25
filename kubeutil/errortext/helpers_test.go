package errortext

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// newMarker returns a value that cannot occur in a public text by chance.
func newMarker(tag string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "MARK-" + tag + "-" + hex.EncodeToString(b)
}

// variants are the forms a marker is searched for: as it is, in base64, and its first seven bytes (a
// text that holds only the first character).
func variants(m string) []string {
	return []string{
		m,
		base64.StdEncoding.EncodeToString([]byte(m)),
		base64.RawStdEncoding.EncodeToString([]byte(m)),
		base64.URLEncoding.EncodeToString([]byte(m)),
		m[:7],
	}
}

// seenIn returns "<marker>" for every marker that shows up in out in any of its forms.
func seenIn(out string, markers ...string) []string {
	var found []string
	for _, m := range markers {
		for _, v := range variants(m) {
			if strings.Contains(out, v) {
				found = append(found, m)
				break
			}
		}
	}
	return found
}

// publicOutputs is every way an error is shown to a person or a program, for the error made by Wrap.
func publicOutputs(t testing.TB, err error, obj Object, step string, opts ...Option) map[string]string {
	t.Helper()
	out := map[string]string{}
	out["PublicText"] = PublicText(err, obj, step, opts...)
	w := Wrap(err, obj, step, opts...)
	if w == nil {
		return out
	}
	out["Error()"] = w.Error()
	out["%v"] = fmt.Sprintf("%v", w)
	out["%+v"] = fmt.Sprintf("%+v", w)
	out["%#v"] = fmt.Sprintf("%#v", w)
	out["%s"] = fmt.Sprintf("%s", w) //nolint:gosimple // the verb is what is tested
	out["%q"] = fmt.Sprintf("%q", w)
	out["%v of a slice"] = fmt.Sprintf("%+v", []error{w})
	out["wrapped again"] = fmt.Errorf("outer: %w", w).Error()
	b, jerr := json.Marshal(w)
	if jerr != nil {
		t.Fatalf("json.Marshal: %v", jerr)
	}
	out["json"] = string(b)
	b, jerr = json.Marshal(struct {
		Err error `json:"err"`
	}{w})
	if jerr != nil {
		t.Fatalf("json.Marshal of a struct: %v", jerr)
	}
	out["json in a struct"] = string(b)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Error("failed", "err", w, slog.Any("other", w))
	out["slog json"] = buf.String()
	buf.Reset()
	slog.New(slog.NewTextHandler(&buf, nil)).Error("failed", "err", w, slog.Any("other", w))
	out["slog text"] = buf.String()
	out["Diagnosis"] = Diagnosis(err, obj, step)
	for i, s := range testStatuses(err) {
		ps := PublicStatus(s, obj, step, opts...)
		pb, merr := json.Marshal(ps)
		if merr != nil {
			t.Fatalf("json.Marshal of a status: %v", merr)
		}
		out[fmt.Sprintf("PublicStatus %d", i)] = string(pb)
	}
	return out
}

// statusErr is an API error made from a status.
func statusErr(s metav1.Status) error { return &apiStatusError{s} }

type apiStatusError struct{ s metav1.Status }

func (e *apiStatusError) Error() string         { return e.s.Message }
func (e *apiStatusError) Status() metav1.Status { return e.s }

// testStatuses lists the API statuses in a tree, as the package reads it.
func testStatuses(err error) []metav1.Status {
	items, _ := collect(err)
	var out []metav1.Status
	for _, it := range items {
		if it.kind == itemStatus {
			out = append(out, it.status)
		}
	}
	return out
}
