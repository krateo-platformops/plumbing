package jwtutil

import (
	"encoding/json"
	"slices"
)

// AuthenticationMethods is the "authentication_methods" claim: the ways the
// person proved who they are at the sign-in the token comes from, as the issuer
// verified them. The names are the issuer's (authn's), not the values of the
// standard "amr" claim (RFC 8176).
//
// A reader must tell three cases apart, and only the first one says anything:
//   - the claim lists methods: Methods returns them;
//   - the token has no such claim (the zero value): it doesn't say, which is
//     never "no second factor";
//   - the claim is there but isn't a list of one or more non-empty strings:
//     Unreadable is true. It says as little as a missing one, and the token
//     stays valid: a claim that only informs must not turn a person away.
//
// A name the reader doesn't know is returned like any other. A reader with a
// closed set should then use none of the list, since part of it could read as a
// weaker sign-in than it was.
type AuthenticationMethods struct {
	methods    []string
	unreadable bool
}

// Methods returns the methods the token states: nil when it states none that
// can be read. The caller may change the slice.
func (m AuthenticationMethods) Methods() []string { return slices.Clone(m.methods) }

// Unreadable reports whether the token has the claim in a form that can't be
// read.
func (m AuthenticationMethods) Unreadable() bool { return m.unreadable }

// IsZero reports whether the token has no such claim; "omitzero" then leaves it
// out.
func (m AuthenticationMethods) IsZero() bool { return len(m.methods) == 0 && !m.unreadable }

// MarshalJSON writes the list.
func (m AuthenticationMethods) MarshalJSON() ([]byte, error) { return json.Marshal(m.methods) }

// UnmarshalJSON never fails: what it can't read is Unreadable. A null is a
// missing claim.
func (m *AuthenticationMethods) UnmarshalJSON(b []byte) error {
	*m = AuthenticationMethods{}
	if string(b) == "null" {
		return nil
	}
	var methods []*string
	if err := json.Unmarshal(b, &methods); err != nil || len(methods) == 0 {
		m.unreadable = true
		return nil
	}
	for _, v := range methods {
		if v == nil || *v == "" {
			*m = AuthenticationMethods{unreadable: true}
			return nil
		}
		m.methods = append(m.methods, *v)
	}
	return nil
}
