package jwtutil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// AccountHash is the "account_hash" claim: which account signed in, as a hash
// of the issuer and the account's id. It is 64 lowercase hex characters, or ""
// when the token doesn't say. Anyone who knows an issuer and an id can compute
// it.
type AccountHash string

// NewAccountHash returns the lowercase hex SHA-256 of issuer, a line feed and
// id, both exactly as given: nothing is trimmed and no case is changed. It
// returns "" when either one is empty or contains a line feed.
func NewAccountHash(issuer, id string) AccountHash {
	if issuer == "" || id == "" {
		return ""
	}
	if strings.Contains(issuer, "\n") || strings.Contains(id, "\n") {
		return ""
	}
	sum := sha256.Sum256([]byte(issuer + "\n" + id))
	return AccountHash(hex.EncodeToString(sum[:]))
}

// UnmarshalJSON reads 64 lowercase hex characters as themselves and anything
// else (another string, a number, null) as "". A validator therefore never
// fails on the claim, and never returns a value that isn't such a hash.
func (h *AccountHash) UnmarshalJSON(b []byte) error {
	*h = ""
	var s string
	if err := json.Unmarshal(b, &s); err != nil || !AccountHash(s).wellFormed() {
		return nil
	}
	*h = AccountHash(s)
	return nil
}

// wellFormed reports whether h is 64 lowercase hex characters.
func (h AccountHash) wellFormed() bool {
	if len(h) != hex.EncodedLen(sha256.Size) {
		return false
	}
	return strings.Trim(string(h), "0123456789abcdef") == ""
}
