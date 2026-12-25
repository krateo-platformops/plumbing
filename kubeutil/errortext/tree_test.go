package errortext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

// aggregate has Errors and no Unwrap, like apimachinery's Aggregate.
type aggregate struct{ errs []error }

func (a aggregate) Error() string   { return "aggregate" }
func (a aggregate) Errors() []error { return a.errs }

func statusWith(reason metav1.StatusReason, code int32, kind, msg string, causes ...metav1.StatusCause) error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: "Failure", Reason: reason, Code: code, Message: msg,
		Details: &metav1.StatusDetails{Kind: kind, Causes: causes}}}
}

func TestEveryMemberOfAJoinIsShown(t *testing.T) {
	var many []error
	for i := 0; i < 30; i++ {
		many = append(many, statusWith("Invalid", 422, "Pod", "m", metav1.StatusCause{Type: "FieldValueInvalid", Field: fmt.Sprintf("spec.f%c", 'a'+i%26) + fmt.Sprint(i)}))
	}
	obj := Object{Kind: "Pod", Name: "p"}
	text := PublicText(errors.Join(many...), obj, "s")
	if len(text) > MaxLength || !strings.HasSuffix(text, "; "+furtherErrors) || !strings.Contains(text, "spec.fa0 ") || !strings.Contains(text, "spec.fb1 ") {
		t.Errorf("30 statuses: %d bytes: %q", len(text), text)
	}
	// 18 statuses that fit: every one is shown and nothing is announced
	few := many[:6]
	text = PublicText(errors.Join(few...), obj, "s")
	if strings.Contains(text, furtherErrors) || !strings.Contains(text, "spec.ff5 ") {
		t.Errorf("6 statuses: %q", text)
	}
	// ours and statuses, in tree order, once each
	a := Wrap(statusWith("Conflict", 409, "ConfigMap", "m1"), configMap, "update")
	b := Wrap(statusWith("Forbidden", 403, "ConfigMap", "m2"), configMap, "create")
	got := PublicText(errors.Join(a, statusWith("NotFound", 404, "ConfigMap", "m"), b, a), configMap, "step")
	want := a.Error() + "; step ConfigMap n/c failed: 404 NotFound; " + b.Error()
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// the sentence is said once, also when one of ours already carries it
	c := Wrap(errors.Join(statusWith("Conflict", 409, "ConfigMap", "m"), errors.New("x")), configMap, "update")
	got = PublicText(errors.Join(c, errors.New("y")), configMap, "step")
	if strings.Count(got, furtherErrors) != 1 || !strings.HasSuffix(got, furtherErrors) {
		t.Errorf("sentence: %q", got)
	}
	if Wrap(c, configMap, "x").Error() != c.Error() {
		t.Error("Wrap of one of ours alone changed its text")
	}
	// the sentence survives a text of full length
	long := Wrap(statusWith("Invalid", 422, "ConfigMap", "m", causesOf(60)...), configMap, "update")
	got = PublicText(errors.Join(long, errors.New("z")), configMap, "step")
	if len(got) > MaxLength || !strings.HasSuffix(got, "; "+furtherErrors) {
		t.Errorf("long: %d bytes, %q", len(got), got[len(got)-60:])
	}
}

func causesOf(n int) []metav1.StatusCause {
	var cs []metav1.StatusCause
	for i := 0; i < n; i++ {
		cs = append(cs, metav1.StatusCause{Type: "FieldValueInvalid", Field: fmt.Sprintf("spec.field%02d", i)})
	}
	return cs
}

func TestSecretLooksAtEveryStatusInTheBudget(t *testing.T) {
	var many []error
	for i := 0; i < 40; i++ {
		many = append(many, statusWith("Invalid", 422, "ConfigMap", "m"))
	}
	many = append(many, statusWith("Invalid", 422, "secrets", "m"))
	if !secretIn(errors.Join(many...), configMap, false) {
		t.Error("the 41st status concerns a Secret")
	}
}

func TestAnAggregateIsReadLikeAJoin(t *testing.T) {
	m := newMarker("agg")
	for name, agg := range map[string]error{
		"own type":     aggregate{[]error{statusWith("Conflict", 409, "ConfigMap", "m1"), errors.New("other " + m)}},
		"apimachinery": utilerrors.NewAggregate([]error{statusWith("Conflict", 409, "ConfigMap", "m1"), errors.New("other " + m)}),
		"wrapped":      fmt.Errorf("x %s: %w", m, aggregate{[]error{statusWith("Conflict", 409, "ConfigMap", "m1"), errors.New("other " + m)}}),
	} {
		got, cl := render(agg, configMap, "update", &options{})
		if !strings.Contains(got, "409 Conflict") || !strings.HasSuffix(got, "; "+furtherErrors) || cl != classShort || len(seenIn(got, m)) > 0 {
			t.Errorf("%s: %q (class %v)", name, got, cl)
		}
		full := FullText(agg, configMap, "update")
		if !strings.Contains(full, m) || strings.Contains(full, "m1") {
			t.Errorf("%s: FullText = %q", name, full)
		}
		if d := Diagnosis(agg, configMap, "update"); !strings.Contains(d, "types=") || len(seenIn(d, m)) > 0 {
			t.Errorf("%s: Diagnosis = %q", name, d)
		}
	}
	// the budget counts it
	doubled := error(aggregate{[]error{errors.New("a")}})
	for i := 0; i < 40; i++ {
		doubled = aggregate{[]error{doubled, doubled}}
	}
	runBounded(t, "aggregate", func() {
		if got := PublicText(doubled, configMap, "x"); !strings.HasSuffix(got, tooManyParts) {
			t.Errorf("aggregate: %q", got)
		}
		_ = FullText(doubled, configMap, "x")
		_ = Diagnosis(doubled, configMap, "x")
	})
	// the class of a child is found by itself
	got, _ := render(aggregate{[]error{statusWith("Conflict", 409, "ConfigMap", "m"), fmt.Errorf("w: %w", errDeadline)}}, configMap, "u", &options{})
	if !strings.HasSuffix(got, "; "+furtherErrors) {
		t.Errorf("%q", got)
	}
}

func TestACustomGroupInTheDetailsShortensThePath(t *testing.T) {
	child := statusWith("Invalid", 422, "Other", "m", metav1.StatusCause{Type: "FieldValueInvalid", Field: "spec.settings.typedkey.deeper"})
	child.(*apierrors.StatusError).ErrStatus.Details.Group = "other.example.org"
	got := PublicText(child, configMap, "write")
	if strings.Contains(got, "typedkey") || !strings.Contains(got, "spec.settings FieldValueInvalid") {
		t.Errorf("%q", got)
	}
	// a built-in group in the details and a built-in object: the path stays long
	own := statusWith("Invalid", 422, "Other", "m", metav1.StatusCause{Type: "FieldValueInvalid", Field: "spec.a.b.c"})
	if got := PublicText(own, configMap, "write"); !strings.Contains(got, "spec.a.b.c ") {
		t.Errorf("%q", got)
	}
}

func TestAMessageExpressionInTheShapeOfARuleShowsNothing(t *testing.T) {
	m := newMarker("author")
	for _, msg := range []string{
		`Invalid value: "string": should match '` + m + `'`,
		`Invalid value: "string": supported values: "` + m + `"`,
		`Invalid value: "string": must be of type string: "` + m + `"`,
		`Invalid value: "string": other.x in body should match '` + m + `'`,
	} {
		st := statusWith("Invalid", 422, "Thing", "m", metav1.StatusCause{Type: "FieldValueInvalid", Field: "spec.x", Message: msg})
		if got := PublicText(st, widget, "update"); len(seenIn(got, m)) > 0 || strings.Contains(got, "rule:") {
			t.Errorf("%q: %q", msg, got)
		}
	}
}

// Every function returns for an aggregate, a join and a chain whatever their size.
func TestDeepAndWideTreesReturn(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		e := errors.New("bottom")
		for i := 0; i < 100000; i++ {
			e = aggregate{[]error{e}}
		}
		_ = PublicText(e, configMap, "x")
		_ = FullText(e, configMap, "x")
		_ = Diagnosis(e, configMap, "x")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("busy")
	}
}

var errDeadline = context.DeadlineExceeded

func TestLeavesAreJudgedOneByOne(t *testing.T) {
	m := newMarker("leaf")
	unknown := errors.New("unknown " + m)
	refused := fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
	pre := "update ConfigMap n/c failed: "
	for name, c := range map[string]struct {
		err   error
		want  string
		class class
	}{
		"deadline, unknown": {errors.Join(context.DeadlineExceeded, unknown), pre + "deadline exceeded; " + furtherErrors, classShort},
		"unknown, deadline": {errors.Join(unknown, context.DeadlineExceeded), pre + "deadline exceeded; " + furtherErrors, classShort},
		"aggregate":         {utilerrors.NewAggregate([]error{context.DeadlineExceeded, unknown}), pre + "deadline exceeded; " + furtherErrors, classShort},
		"deadline, refused": {errors.Join(context.DeadlineExceeded, refused), pre + "deadline exceeded; connection refused", classKnown},
		"same twice":        {errors.Join(context.DeadlineExceeded, context.DeadlineExceeded), pre + "deadline exceeded", classKnown},
		"unknown, unknown":  {errors.Join(unknown, errors.New("other")), pre + "*errors.errorString (its text is not shown here); " + furtherErrors, classShort},
	} {
		got, cl := render(c.err, configMap, "update", &options{})
		if got != c.want || cl != c.class || len(seenIn(got, m)) > 0 {
			t.Errorf("%s: %q (class %v), want %q (class %v)", name, got, cl, c.want, c.class)
		}
	}
	if Diagnosis(errors.Join(context.DeadlineExceeded, unknown), configMap, "update") == "" {
		t.Error("Diagnosis of a join with an unknown member")
	}
	if Diagnosis(errors.Join(context.DeadlineExceeded, refused), configMap, "update") != "" {
		t.Error("Diagnosis of a join of classes")
	}
}
