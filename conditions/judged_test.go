package conditions_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

func TestJudgedAnnotationsAreExactlyThirteen(t *testing.T) {
	want := []string{
		"core.krateo.io/abandon-remote-seed",
		"krateo.io/deletion-policy",
		"krateo.io/external-create-failed",
		"krateo.io/external-create-pending",
		"krateo.io/external-create-succeeded",
		"krateo.io/external-name",
		"krateo.io/gracefully-paused",
		"krateo.io/gracefully-paused-time",
		"krateo.io/hooks-unverified",
		"krateo.io/interrupted-install-recovery",
		"krateo.io/management-policy",
		"krateo.io/paused",
		"krateo.io/values-schema",
	}
	var got []string
	for _, a := range conditions.JudgedAnnotations() {
		got = append(got, a.Key)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("judged keys = %v, want %v", got, want)
	}
}

func TestJudgedAnnotationsRowsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, a := range conditions.JudgedAnnotations() {
		if a.Why == "" {
			t.Errorf("%s has an empty Why", a.Key)
		}
		if seen[a.Key] {
			t.Errorf("duplicate key %s", a.Key)
		}
		seen[a.Key] = true
	}
}

func TestJudgedAnnotationsReturnsACopy(t *testing.T) {
	a := conditions.JudgedAnnotations()
	first := a[0].Key
	a[0].Key = "mutated"
	a[1] = conditions.JudgedAnnotation{}
	b := conditions.JudgedAnnotations()
	if b[0].Key != first || b[1].Key == "" {
		t.Fatalf("mutating the returned slice changed the table: %v", b[:2])
	}
}

func TestIsJudgedAnnotation(t *testing.T) {
	for _, c := range []struct {
		key  string
		want bool
	}{
		{"krateo.io/paused", true},
		{"core.krateo.io/abandon-remote-seed", true},
		{"krateo.io/drift-repeats", false},
		{"krateo.io/composition-version", false},
		{"krateo.io/traceparent", false},
		{"", false},
	} {
		if got := conditions.IsJudgedAnnotation(c.key); got != c.want {
			t.Errorf("IsJudgedAnnotation(%q) = %v, want %v", c.key, got, c.want)
		}
	}
}

func TestStatusFieldObservedAnnotationsDigestBytes(t *testing.T) {
	if conditions.StatusFieldObservedAnnotationsDigest != "observedAnnotationsDigest" {
		t.Fatalf("field name bytes changed: %q", conditions.StatusFieldObservedAnnotationsDigest)
	}
}

// canon hashes a hand-built canonical byte string.
func canon(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestJudgedAnnotationsDigestVectors(t *testing.T) {
	const (
		emptyHex  = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		pausedHex = "sha256:5407d171b458e79b79028d73f58f5892d81061bf3f1f4ebbc0370d9eb9386a8b"
		emptyVal  = "sha256:e6f422bcb5aeb3196425325dfedf8d70ada1e95a88691c38a6af3119f7539532"
		colonHex  = "sha256:1d746cfeef787edae497d76aa3355dbb7a0cc11d80887e1d3d0b303ea0faeb0b"
	)
	d := conditions.JudgedAnnotationsDigest

	// (a)
	if got := d(nil); got != emptyHex || got != canon("") {
		t.Errorf("nil map = %s, want %s", got, emptyHex)
	}
	if got := d(map[string]string{}); got != emptyHex {
		t.Errorf("empty map = %s", got)
	}
	// (b)
	paused := map[string]string{"krateo.io/paused": "true"}
	if got := d(paused); got != pausedHex || got != canon("16:krateo.io/paused4:true") {
		t.Errorf("paused = %s, want %s", got, pausedHex)
	}
	// (c)
	noisy := map[string]string{
		"krateo.io/paused":              "true",
		"krateo.io/drift-repeats":       "7",
		"krateo.io/traceparent":         "00-abc",
		"krateo.io/composition-version": "v1",
		"unrelated":                     "x",
	}
	if got := d(noisy); got != pausedHex {
		t.Errorf("unlisted keys changed the digest: %s", got)
	}
	// (d)
	if got := d(map[string]string{"krateo.io/paused": ""}); got == emptyHex || got != emptyVal || got != canon("16:krateo.io/paused0:") {
		t.Errorf("present-but-empty = %s, want %s (and != %s)", got, emptyVal, emptyHex)
	}
	// (e) sorted by key bytes regardless of insertion order; management-policy sorts before paused.
	two := map[string]string{}
	two["krateo.io/paused"] = "true"
	two["krateo.io/management-policy"] = "abc"
	other := map[string]string{}
	other["krateo.io/management-policy"] = "abc"
	other["krateo.io/paused"] = "true"
	want := canon("27:krateo.io/management-policy3:abc16:krateo.io/paused4:true")
	if a, b := d(two), d(other); a != b || a != want {
		t.Errorf("order-dependent digest: %s vs %s, want %s", a, b, want)
	}
	// (f) the length prefix keeps a value holding ':' and digits unambiguous.
	colon := map[string]string{"krateo.io/external-name": "1:a"}
	got := d(colon)
	if got != colonHex || got != canon("23:krateo.io/external-name3:1:a") {
		t.Errorf("colon value = %s, want %s", got, colonHex)
	}
	for _, collide := range []string{
		"krateo.io/external-name1:a",           // no lengths at all
		"23:krateo.io/external-name1:a",        // key length only
		"23:krateo.io/external-name1:1:a",      // wrong value length
	} {
		if got == canon(collide) {
			t.Errorf("digest collides with %q", collide)
		}
	}
	// A value that mimics the framing of a second entry must differ from two real entries.
	fake := map[string]string{"krateo.io/external-name": "1:a16:krateo.io/paused4:true"}
	real := map[string]string{"krateo.io/external-name": "1:a", "krateo.io/paused": "true"}
	if d(fake) == d(real) {
		t.Errorf("framing ambiguity: %s", fmt.Sprint(d(fake)))
	}
}
