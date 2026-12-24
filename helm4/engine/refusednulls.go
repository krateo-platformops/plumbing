package engine

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// refusedNullsTransport repeats a server-side apply without the nulls the server refused.
//
// Charts render `key:` with nothing behind it, which is a null. When a custom resource is CREATED, the server drops a
// null whose field is neither nullable nor has a default (apiextensions PruneNonNullableNullsWithoutDefaults); on a
// server-side apply it does not, and answers 422 for the same object (measured on 1.32 and 1.36). Every other null
// means the same to both, and some mean something: null on a nullable field with a default is not the default. So
// nothing is dropped on suspicion: only a null we sent, at a field the server names as having the wrong type.
type refusedNullsTransport struct{ next http.RoundTripper }

// droppingRefusedNulls is a copy of cfg whose requests go through refusedNullsTransport.
func droppingRefusedNulls(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &refusedNullsTransport{next: rt} })
	return cfg
}

func (t *refusedNullsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil || resp == nil || resp.Body == nil || resp.StatusCode != http.StatusUnprocessableEntity ||
		r.Method != http.MethodPatch || r.Header.Get("Content-Type") != string(types.ApplyPatchType) || r.GetBody == nil {
		return resp, err
	}
	answer, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(answer))
	if rerr != nil {
		return resp, nil
	}
	sent, err := r.GetBody()
	if err != nil {
		return resp, nil
	}
	defer sent.Close()
	body, ok := withoutRefusedNulls(sent, answer)
	if !ok {
		return resp, nil
	}
	again := r.Clone(r.Context())
	again.Body = io.NopCloser(bytes.NewReader(body))
	again.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	again.ContentLength = int64(len(body))
	return t.next.RoundTrip(again)
}

// withoutRefusedNulls is the sent object without the nulls answer names; false: it names none of them.
func withoutRefusedNulls(sent io.Reader, answer []byte) ([]byte, bool) {
	var st metav1.Status
	if json.Unmarshal(answer, &st) != nil || st.Details == nil {
		return nil, false
	}
	var refused []string
	for _, c := range st.Details.Causes {
		if c.Type == "FieldValueTypeInvalid" { // field.ErrorTypeTypeInvalid; metav1 has no name for it
			refused = append(refused, c.Field)
		}
	}
	if len(refused) == 0 {
		return nil, false
	}
	var obj map[string]any
	d := json.NewDecoder(sent)
	d.UseNumber()
	if d.Decode(&obj) != nil || !dropNulls(obj, "", refused) {
		return nil, false
	}
	body, err := json.Marshal(obj)
	return body, err == nil
}

// dropNulls removes from v the keys that hold null at one of the paths. A null that is an item of a list stays: the
// server keeps it on a create too.
func dropNulls(v any, at string, paths []string) (dropped bool) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			p := k
			if at != "" {
				p = at + "." + k
			}
			if x == nil {
				if slices.Contains(paths, p) {
					delete(v, k)
					dropped = true
				}
				continue
			}
			dropped = dropNulls(x, p, paths) || dropped
		}
	case []any:
		for i, x := range v {
			dropped = dropNulls(x, at+"["+strconv.Itoa(i)+"]", paths) || dropped
		}
	}
	return dropped
}
