package errortext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

func TestOf(t *testing.T) {
	name := types.NamespacedName{Namespace: "team-a", Name: "web"}
	for _, c := range []struct {
		what string
		arg  Arg
		want string
	}{
		{"object", Of(Object{Group: "apps", Kind: "Deployment", Namespace: "team-a", Name: "web"}), "Deployment team-a/web"},
		{"object without a namespace", Of(Object{Kind: "ClusterRole", Name: "reader"}), "ClusterRole reader"},
		{"object with only a kind", Of(Object{Kind: "rolebindings"}), "rolebindings"},
		{"empty object", Of(Object{}), ""},
		{"namespaced name", Of(name), "team-a/web"},
		{"name alone", Of(types.NamespacedName{Name: "web"}), "web"},
		{"GroupKind", Of(schema.GroupKind{Group: "example.org", Kind: "Widget"}), "Widget.example.org"},
		{"GroupKind, empty group", Of(schema.GroupKind{Kind: "Widget"}), "Widget"},
		{"GroupVersionKind", Of(schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Widget"}), "Widget.v1.example.org"},
		{"GroupVersionKind, empty group", Of(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}), "Pod.v1"},
		{"GroupResource", Of(schema.GroupResource{Group: "example.org", Resource: "widgets"}), "widgets.example.org"},
		{"GroupVersionResource", Of(schema.GroupVersionResource{Group: "example.org", Version: "v1-2-3", Resource: "widgets"}), "widgets.v1-2-3.example.org"},
		{"file", Of(File("templates/role.yaml")), "templates/role.yaml"},
		{"file of another form", Of(File("templates/a b.yaml")), ""},
		{"file too long", Of(File(strings.Repeat("a", 121))), ""},
		{"int", Of(3), "3"},
		{"int32", Of(int32(-3)), "-3"},
		{"int64", Of(int64(1) << 40), "1099511627776"},
		{"duration", Of(90 * time.Second), "1m30s"},
		{"names are cleaned", Of(types.NamespacedName{Namespace: "a b", Name: "c\nd{}"}), "a?b/c?d??"},
	} {
		if c.arg.text != c.want {
			t.Errorf("%s: %q, want %q", c.what, c.arg.text, c.want)
		}
	}
}

func TestOfAList(t *testing.T) {
	names := func(n, length int) []types.NamespacedName {
		var out []types.NamespacedName
		for i := range n {
			out = append(out, types.NamespacedName{Namespace: "ns", Name: fmt.Sprintf("%s%d", strings.Repeat("x", length-1), i%10)})
		}
		return out
	}
	if got := Of([]types.NamespacedName(nil)).text; got != "" {
		t.Errorf("an empty list: %q", got)
	}
	if got := Of(names(2, 1)).text; got != "ns/0, ns/1" {
		t.Errorf("two names: %q", got)
	}
	if got := Of(names(10, 1)).text; strings.Contains(got, "more") || strings.Count(got, ", ") != 9 {
		t.Errorf("ten names are all shown: %q", got)
	}
	if got := Of(names(13, 1)).text; !strings.HasSuffix(got, "ns/9 and 3 more") {
		t.Errorf("thirteen names: %q", got)
	}
	got := Of(names(10, 200)).text
	if len(got) > maxListBytes+len(" and 10 more") || !strings.HasSuffix(got, " and 9 more") {
		t.Errorf("long names: %d bytes, %q", len(got), got[max(0, len(got)-20):])
	}
	if got := Of(make([]types.NamespacedName, 2)).text; got != "?, ?" {
		t.Errorf("empty names: %q", got)
	}
}

func TestNewfPlaces(t *testing.T) {
	a, b := Of(1), Of(2)
	for _, c := range []struct {
		got  *Error
		want string
	}{
		{Newf("no place"), "no place"},
		{Newf("{} and {}", a, b), "1 and 2"},
		{Newf("{}{}", a, b), "12"},
		{Newf("too few: {} {}", a), "too few: 1 ?"},
		{Newf("too many: {}", a, b), "too many: 1"},
		{Newf("no place at all", a), "no place at all"},
		{Newf("the zero argument: {}", Arg{}), "the zero argument: ?"},
		{Newf("printf means nothing: %s %d %!", a), "printf means nothing: %s %d %!"},
		{Newf("{ } {", a), "{ } {"},
	} {
		if c.got.Error() != c.want {
			t.Errorf("%q, want %q", c.got, c.want)
		}
		if c.got.Unwrap() != nil {
			t.Errorf("%q wraps something", c.got)
		}
	}
	// what an argument holds is never read as a place
	if got := fmt.Sprint(Newf("{} {}", Arg{text: "{}"}, b)); got != "{} 2" {
		t.Errorf("a place inside an argument was filled: %q", got)
	}
	if got := Newf(fixed(strings.Repeat("x", 2*MaxLength)) + "{}"); len(got.Error()) != MaxLength {
		t.Errorf("the text has %d bytes", len(got.Error()))
	}
}

func TestWithf(t *testing.T) {
	if err := Withf(nil, "reading {}", Of(1)); err != nil {
		t.Fatalf("nil gives %v", err)
	}
	marker := newMarker("cause")
	cause := apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, marker)
	err := Withf(cause, "reading {} on the target", Of(Object{Kind: "ConfigMap", Namespace: "ns", Name: "settings"}))
	const words = "reading ConfigMap ns/settings on the target: "
	if want := words + PublicText(cause, Object{}, ""); err.Error() != want {
		t.Errorf("%q, want %q", err, want)
	}
	if found := seenIn(err.Error(), marker); len(found) > 0 {
		t.Errorf("the text of the cause is in %q", err)
	}
	if !apierrors.IsNotFound(err) || !errors.Is(err, cause) {
		t.Error("the cause isn't found")
	}
	// the same text as With gives for the same words
	if a, b := Withf(cause, "reading it"), With(cause, "reading it"); a.Error() != b.Error() {
		t.Errorf("Withf %q, With %q", a, b)
	}
}

func TestSentinelWithf(t *testing.T) {
	sentinel := New("the object belongs to somebody else")
	other := New("the object belongs to somebody else")
	name := Of(types.NamespacedName{Namespace: "ns", Name: "web"})

	err := sentinel.Withf(nil, "adopting {}", name)
	if want := "the object belongs to somebody else: adopting ns/web"; err == nil || err.Error() != want {
		t.Fatalf("without a cause: %v, want %q", err, want)
	}
	if !errors.Is(err, sentinel) || errors.Is(err, other) {
		t.Error("without a cause: the sentinel, and only this one, must be found")
	}

	marker := newMarker("text")
	cause := apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, marker, errors.New(marker))
	err = sentinel.Withf(cause, "ownership {}", name)
	if want := "the object belongs to somebody else: ownership ns/web: " + PublicText(cause, Object{}, ""); err.Error() != want {
		t.Errorf("with a cause: %q, want %q", err, want)
	}
	if !errors.Is(err, sentinel) || !errors.Is(err, cause) || !apierrors.IsConflict(err) {
		t.Error("the sentinel and the cause must both be found")
	}
	last := err
	for next := errors.Unwrap(last); next != nil; next = errors.Unwrap(last) {
		last = next
	}
	if last != error(cause) {
		t.Errorf("following Unwrap ends at %T, want the cause", last)
	}
	if found := seenIn(fmt.Sprintf("%v %+v %#v %q", err, err, err, err), marker); len(found) > 0 {
		t.Errorf("the text of the cause is in %q", err)
	}
	// wrapped again, the text and what is found stay
	again := With(Wrap(err, Object{Kind: "Lease"}, "update"), "second step")
	if want := "second step: " + err.Error(); again.Error() != want || !errors.Is(again, sentinel) || !apierrors.IsConflict(again) {
		t.Errorf("wrapped again: %q, want %q", again, want)
	}

	if err := sentinel.Withf(context.DeadlineExceeded, ""); err.Error() != "the object belongs to somebody else: deadline exceeded" {
		t.Errorf("no words: %q", err)
	}
	var none *Error
	if err := none.Withf(nil, "words"); err == nil || err.Error() != "words" {
		t.Errorf("a nil sentinel without a cause: %v", err)
	}
	if err := none.Withf(context.Canceled, "words"); err.Error() != "words: canceled" || !errors.Is(err, context.Canceled) {
		t.Errorf("a nil sentinel with a cause: %v", err)
	}
}

// What an error remembers (a Secret, an unrecognised cause) decides what Diagnosis and FullText give later.
func TestWithfRemembers(t *testing.T) {
	marker := newMarker("unknown")
	cause := errors.New(marker)
	sentinel := New("the sentinel")
	plain, secret := Of(Object{Kind: "ConfigMap", Name: "a"}), Of(Object{Kind: "Secret", Name: "a"})

	for what, build := range map[string]func(Arg) error{
		"Withf":              func(a Arg) error { return Withf(cause, "reading {}", a) },
		"the sentinel's":     func(a Arg) error { return sentinel.Withf(cause, "reading {}", a) },
		"a sentinel in With": func(a Arg) error { return With(sentinel.Withf(cause, "reading {}", a), "outer") },
	} {
		err := build(plain)
		if found := seenIn(err.Error(), marker); len(found) > 0 {
			t.Errorf("%s: the cause is in the public text %q", what, err)
		}
		if Diagnosis(err, Object{Kind: "ConfigMap"}, "read") == "" {
			t.Errorf("%s: no Diagnosis of an unrecognised cause", what)
		}
		if got := FullText(err, Object{Kind: "ConfigMap"}, "read"); got != marker {
			t.Errorf("%s: FullText = %q, want the cause", what, got)
		}
		if got := FullText(build(secret), Object{Kind: "ConfigMap"}, "read"); got != "" {
			t.Errorf("%s: FullText for a Secret = %q", what, got)
		}
	}
	for what, a := range map[string]Arg{
		"GroupKind":            Of(schema.GroupKind{Kind: "Secret"}),
		"GroupVersionKind":     Of(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}),
		"GroupResource":        Of(schema.GroupResource{Resource: "secrets"}),
		"GroupVersionResource": Of(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}),
	} {
		if !a.secret {
			t.Errorf("%s of a Secret isn't remembered", what)
		}
	}
	// also when the argument has no place in the words
	if got := FullText(Withf(cause, "reading", secret), Object{Kind: "ConfigMap"}, "read"); got != "" {
		t.Errorf("FullText for a Secret without a place = %q", got)
	}
}

// Long words are cut, not the reason: what the API server answered stays in the text.
func TestLongWordsLeaveRoomForTheCause(t *testing.T) {
	long := types.NamespacedName{Namespace: strings.Repeat("n", 253), Name: strings.Repeat("w", 253)}
	var list []types.NamespacedName
	for range 20 {
		list = append(list, types.NamespacedName{Namespace: "ns", Name: strings.Repeat("x", 100)})
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "a", errors.New("no"))
	args := []Arg{Of(list), Of(long), Of(long)}
	for what, err := range map[string]error{
		"Withf":          Withf(forbidden, "reading {} for {} and {}", args...),
		"the sentinel's": New("the sentinel").Withf(forbidden, "reading {} for {} and {}", args...),
		"two causes":     Withf(errors.Join(forbidden, errors.New("other")), "reading {} for {} and {}", args...),
	} {
		got := err.Error()
		if len(got) > MaxLength || !strings.Contains(got, ": 403 Forbidden") {
			t.Errorf("%s: %d bytes, the end is %q", what, len(got), got[max(0, len(got)-80):])
		}
	}
	if got := Withf(forbidden, "reading {} for {} and {}", args...).Error(); !strings.HasSuffix(got, PublicText(forbidden, Object{}, "")) {
		t.Errorf("a short cause is cut: %q", got[len(got)-80:])
	}
	// short words are never cut for a long cause
	words := "reading the settings"
	if got := With(New(fixed(strings.Repeat("y", MaxLength))), fixed(words)).Error(); len(got) != MaxLength || !strings.HasPrefix(got, words+": yyy") {
		t.Errorf("a long cause: %d bytes, %q", len(got), got[:40])
	}
}
