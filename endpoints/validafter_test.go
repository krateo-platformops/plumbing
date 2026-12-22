package endpoints

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func secretWith(name, validAfter string, set bool) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}}
	if set {
		s.Annotations = map[string]string{ValidAfterAnnotation: validAfter}
	}
	return s
}

func TestCheckValidAfter(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	const limit = "2026-12-22T10:00:00Z"
	for _, tc := range []struct {
		name string
		sec  *corev1.Secret
		iat  time.Time
		want ValidAfter
	}{
		{"nil Secret", nil, base, ValidAfterNoSecret},
		{"nil Secret, no iat", nil, time.Time{}, ValidAfterNoSecret},
		{"no annotation", secretWith("s", "", false), base, ValidAfterCurrent},
		{"no annotation, no iat", secretWith("s", "", false), time.Time{}, ValidAfterCurrent},
		{"the same second", secretWith("s", limit, true), base, ValidAfterCurrent},
		{"one second before", secretWith("s", limit, true), base.Add(-time.Second), ValidAfterEnded},
		{"one second after", secretWith("s", limit, true), base.Add(time.Second), ValidAfterCurrent},
		{"a nanosecond before", secretWith("s", limit, true), base.Add(-time.Nanosecond), ValidAfterEnded},
		{"a fraction after the second", secretWith("s", limit, true), base.Add(500 * time.Millisecond), ValidAfterCurrent},
		{"a fraction before the next second is not truncated up", secretWith("s", "2026-12-22T10:00:01Z", true), base.Add(900 * time.Millisecond), ValidAfterEnded},
		{"iat in another zone, same instant", secretWith("s", limit, true), base.In(time.FixedZone("x", 5*3600+1800)), ValidAfterCurrent},
		{"iat in another zone, an hour before", secretWith("s", limit, true), base.Add(-time.Hour).In(time.FixedZone("x", -7*3600)), ValidAfterEnded},
		{"annotation in another zone, same instant", secretWith("s", "2026-12-22T12:00:00+02:00", true), base, ValidAfterCurrent},
		{"annotation in another zone, iat a second before", secretWith("s", "2026-12-22T12:00:00+02:00", true), base.Add(-time.Second), ValidAfterEnded},
		{"annotation with a fraction", secretWith("s", "2026-12-22T10:00:00.5Z", true), base, ValidAfterEnded},
		{"annotation with a fraction, iat at it", secretWith("s", "2026-12-22T10:00:00.5Z", true), base.Add(500 * time.Millisecond), ValidAfterCurrent},
		{"no iat with an annotation", secretWith("s", limit, true), time.Time{}, ValidAfterEnded},
		{"garbage", secretWith("s", "yesterday", true), base, ValidAfterUnreadable},
		{"empty annotation", secretWith("s", "", true), base, ValidAfterUnreadable},
		{"garbage, no iat", secretWith("s", "yesterday", true), time.Time{}, ValidAfterUnreadable},
		{"whitespace around it", secretWith("s", " "+limit+" ", true), base, ValidAfterUnreadable},
		{"a date only", secretWith("s", "2026-12-22", true), base, ValidAfterUnreadable},
		{"unix seconds", secretWith("s", "1797933600", true), base, ValidAfterUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckValidAfter(tc.sec, tc.iat); got != tc.want {
				t.Errorf("CheckValidAfter = %v, want %v", got, tc.want)
			}
		})
	}
}

// One function for every Secret of the person: the session Secret under both
// of its names, and the step-up Secret.
func TestCheckValidAfterEverySecretOfAPerson(t *testing.T) {
	iat := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	names := SessionSecretNames("john.doe")
	if len(names) < 2 {
		t.Fatalf("a username with a dot has two session names, got %v", names)
	}
	names = append(names, "john.doe"+StepUpSuffix)
	for _, n := range names {
		if got := CheckValidAfter(secretWith(n, FormatValidAfter(iat.Add(time.Second)), true), iat); got != ValidAfterEnded {
			t.Errorf("%s: %v, want ended", n, got)
		}
		if got := CheckValidAfter(secretWith(n, FormatValidAfter(iat), true), iat); got != ValidAfterCurrent {
			t.Errorf("%s: %v, want current", n, got)
		}
	}
}

func TestFormatValidAfter(t *testing.T) {
	for _, tc := range []struct {
		in   time.Time
		want string
	}{
		{time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC), "2026-12-22T10:00:00Z"},
		{time.Date(2026, 12, 22, 10, 0, 0, 1, time.UTC), "2026-12-22T10:00:01Z"},
		{time.Date(2026, 12, 22, 10, 0, 0, 999999999, time.UTC), "2026-12-22T10:00:01Z"},
		{time.Date(2026, 12, 22, 10, 0, 0, 500_000_000, time.UTC), "2026-12-22T10:00:01Z"},
		{time.Date(2026, 12, 22, 23, 59, 59, 1, time.UTC), "2026-12-23T00:00:00Z"},
		{time.Date(2026, 12, 22, 12, 0, 0, 1, time.FixedZone("x", 2*3600)), "2026-12-22T10:00:01Z"},
		{time.Date(2026, 12, 22, 12, 0, 0, 0, time.FixedZone("x", 2*3600)), "2026-12-22T10:00:00Z"},
	} {
		if got := FormatValidAfter(tc.in); got != tc.want {
			t.Errorf("FormatValidAfter(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// What it writes is what CheckValidAfter reads, and a token of the second
	// "end" ran in is void.
	endedAt := time.Date(2026, 12, 22, 10, 0, 0, 400_000_000, time.UTC)
	sec := secretWith("s", FormatValidAfter(endedAt), true)
	if got := CheckValidAfter(sec, endedAt.Truncate(time.Second)); got != ValidAfterEnded {
		t.Errorf("a token of the same second: %v, want ended", got)
	}
	if got := CheckValidAfter(sec, endedAt.Truncate(time.Second).Add(time.Second)); got != ValidAfterCurrent {
		t.Errorf("a token of the next second: %v, want current", got)
	}
}

func TestLaterValidAfterNeverMovesBack(t *testing.T) {
	for _, tc := range []struct {
		name, existing, candidate, want string
		wantErr                         bool
	}{
		{"none stored", "", "2026-12-22T10:00:05Z", "2026-12-22T10:00:05Z", false},
		{"later wins", "2026-12-22T10:00:05Z", "2026-12-22T10:00:09Z", "2026-12-22T10:00:09Z", false},
		{"earlier never moves it back", "2026-12-22T10:00:09Z", "2026-12-22T10:00:05Z", "2026-12-22T10:00:09Z", false},
		{"equal", "2026-12-22T10:00:05Z", "2026-12-22T10:00:05Z", "2026-12-22T10:00:05Z", false},
		{"another zone, compared as instants", "2026-12-22T12:00:09+02:00", "2026-12-22T10:00:05Z", "2026-12-22T10:00:09Z", false},
		{"a fraction is rounded up", "", "2026-12-22T10:00:05.1Z", "2026-12-22T10:00:06Z", false},
		{"a stored fraction is rounded up, not lost", "2026-12-22T10:00:05.9Z", "2026-12-22T10:00:05Z", "2026-12-22T10:00:06Z", false},
		{"garbage stored", "soon", "2026-12-22T10:00:05Z", "", true},
		{"garbage candidate", "2026-12-22T10:00:05Z", "soon", "", true},
		{"empty candidate", "2026-12-22T10:00:05Z", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LaterValidAfter(tc.existing, tc.candidate)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("LaterValidAfter(%q, %q) = %q, %v; want %q, error %v", tc.existing, tc.candidate, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestValidAfterString(t *testing.T) {
	for v, want := range map[ValidAfter]string{ValidAfterCurrent: "current", ValidAfterEnded: "ended", ValidAfterUnreadable: "unreadable", ValidAfterNoSecret: "no-secret", ValidAfter(99): "unknown"} {
		if v.String() != want {
			t.Errorf("%d: %q, want %q", v, v.String(), want)
		}
	}
}

// A variable nobody set is no outcome, and never "current".
func TestValidAfterZeroValueIsNotCurrent(t *testing.T) {
	var unset ValidAfter
	if unset == ValidAfterCurrent || unset.String() != "unknown" {
		t.Fatalf("the zero value reads as %q", unset)
	}
}
