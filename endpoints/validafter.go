package endpoints

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// ValidAfterAnnotation is the annotation on a person's Secret that says "end
// this sign-in now" (authn#260): the moment before which no token of the person
// counts any more. Its value is RFC 3339, whole seconds, UTC (FormatValidAfter).
// authn writes it, in the same update that removes the credential, on every
// Secret of the person: the session Secret under each of its names
// (SessionSecretNames) and the step-up Secret (StepUpSuffix). It is kept at
// every later sign-in and copied to a rewritten step-up Secret, so it survives
// rewriting, the sweep and re-creation, and it never moves back
// (LaterValidAfter).
//
// A token counts only if its iat is NOT BEFORE valid-after (CheckValidAfter),
// one comparison for every component.
const ValidAfterAnnotation = "authn.krateo.io/valid-after"

// ValidAfter is what a Secret says about a token: the outcome of
// CheckValidAfter. A caller answers and logs each value differently, and serves
// the token only on ValidAfterCurrent (or ValidAfterNoSecret, when it decides to).
//
// The zero value is none of the outcomes ("unknown"), so a variable nobody set
// never reads as ValidAfterCurrent.
type ValidAfter int

const (
	// ValidAfterCurrent: the token counts: the Secret carries no valid-after,
	// or the token's iat is not before it.
	ValidAfterCurrent ValidAfter = iota + 1
	// ValidAfterEnded: the Secret carries a valid-after and the token's iat is
	// before it, or the token has no iat. The sign-in was ended; the person
	// signs in again.
	ValidAfterEnded
	// ValidAfterUnreadable: the annotation is present and can't be parsed
	// (empty, not RFC 3339). Refuse: a limit that can't be read is not "no
	// limit".
	ValidAfterUnreadable
	// ValidAfterNoSecret: there is no Secret to read. The caller decides (a
	// reader that finds no Secret of its own refuses or falls back as it
	// would without this check).
	ValidAfterNoSecret
)

// String names the outcome, for logs.
func (v ValidAfter) String() string {
	switch v {
	case ValidAfterCurrent:
		return "current"
	case ValidAfterEnded:
		return "ended"
	case ValidAfterUnreadable:
		return "unreadable"
	case ValidAfterNoSecret:
		return "no-secret"
	}
	return "unknown"
}

// CheckValidAfter says whether a token issued at iat still counts, by what sec
// carries in ValidAfterAnnotation. iat is the token's "iat" claim as jwtutil
// gives it (KrateoClaims.IssuedAt.Time, a *jwt.NumericDate that keeps any
// fraction of a second the issuer wrote); pass the zero time for a token
// without one. It compares the full instants, never a truncation of either.
//
//   - sec nil: ValidAfterNoSecret.
//   - no annotation: ValidAfterCurrent, whatever iat is (no limit).
//   - annotation that does not parse: ValidAfterUnreadable.
//   - annotation and no iat: ValidAfterEnded (void once there is a limit).
//   - iat before the annotation: ValidAfterEnded; iat equal to it or later:
//     ValidAfterCurrent.
//
// It works on any Secret of the person: the session Secret under either of its
// names, and the step-up Secret.
func CheckValidAfter(sec *corev1.Secret, iat time.Time) ValidAfter {
	if sec == nil {
		return ValidAfterNoSecret
	}
	raw, ok := sec.GetAnnotations()[ValidAfterAnnotation]
	if !ok {
		return ValidAfterCurrent
	}
	limit, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return ValidAfterUnreadable
	}
	if iat.IsZero() || iat.Before(limit) {
		return ValidAfterEnded
	}
	return ValidAfterCurrent
}

// FormatValidAfter is t rounded UP to the next whole second (a time already on
// a second stays), in UTC, as RFC 3339: the value to write in
// ValidAfterAnnotation. authn issues nothing new until that second is reached,
// so a token of the second "end" ran in is void and a real new sign-in is
// never hit.
func FormatValidAfter(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond() != 0 {
		t = t.Truncate(time.Second).Add(time.Second)
	}
	return t.Format(time.RFC3339)
}

// LaterValidAfter is the later of two valid-after values, so a stored one never
// moves back: existing is what a Secret carries (empty: none), candidate what
// the caller wants to write. The result is in FormatValidAfter's form. It
// returns an error when either value does not parse, and then the caller must
// keep what it has rather than write a lower one; an empty candidate is an error.
func LaterValidAfter(existing, candidate string) (string, error) {
	c, err := time.Parse(time.RFC3339, candidate)
	if err != nil {
		return "", fmt.Errorf("valid-after candidate %q: %w", candidate, err)
	}
	if existing == "" {
		return FormatValidAfter(c), nil
	}
	e, err := time.Parse(time.RFC3339, existing)
	if err != nil {
		return "", fmt.Errorf("valid-after on the Secret %q: %w", existing, err)
	}
	if e.After(c) {
		return FormatValidAfter(e), nil
	}
	return FormatValidAfter(c), nil
}
