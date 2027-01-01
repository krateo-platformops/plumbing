package jwtutil_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/krateo-platformops/plumbing/jwtutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hashIssuer = "https://issuer.example/realms/a"
	// printf 'https://issuer.example/realms/a\n1' | sha256sum
	hashOfOne = "b465c3ca3c5da8eb1daf18243752b7c0a0b677e065b646fde9b96ce21eb43c6f"
)

// The value is the SHA-256 of the issuer, a line feed and the id.
func TestNewAccountHash(t *testing.T) {
	assert.Equal(t, jwtutil.AccountHash(hashOfOne), jwtutil.NewAccountHash(hashIssuer, "1"))
}

// Both parts are hashed exactly as given: a space, a carriage return, a slash
// or another case is another account.
func TestNewAccountHashTakesThePartsAsGiven(t *testing.T) {
	seen := map[jwtutil.AccountHash]string{}
	for _, p := range [][2]string{
		{hashIssuer, "a"},
		{hashIssuer, "A"},
		{hashIssuer, " a"},
		{hashIssuer, "a "},
		{hashIssuer, "a\r"},
		{hashIssuer + "/", "a"},
		{hashIssuer + " ", "a"},
		{" " + hashIssuer, "a"},
		{strings.ToUpper(hashIssuer), "a"},
		{"a", hashIssuer},
	} {
		h := jwtutil.NewAccountHash(p[0], p[1])
		assert.Regexp(t, `^[0-9a-f]{64}$`, string(h))
		name := p[0] + "|" + p[1]
		assert.Empty(t, seen[h], "%q has the hash of another account", name)
		seen[h] = name
	}
}

// A part that is empty or has a line feed gives no value.
func TestNewAccountHashWithoutAUsablePart(t *testing.T) {
	for name, p := range map[string][2]string{
		"no issuer":                    {"", "1"},
		"no id":                        {hashIssuer, ""},
		"neither":                      {"", ""},
		"a line feed in the issuer":    {"https://issuer.example\n/realms/a", "1"},
		"a line feed ends the issuer":  {hashIssuer + "\n", "1"},
		"a line feed in the id":        {hashIssuer, "1\n2"},
		"a line feed starts the id":    {hashIssuer, "\n1"},
		"the issuer is only line feed": {"\n", "1"},
		"the id is only line feed":     {hashIssuer, "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, jwtutil.AccountHash(""), jwtutil.NewAccountHash(p[0], p[1]))
		})
	}
}

// The value is signed as a string and comes back through both validators; the
// rest of the token is what it was.
func TestCreateTokenCarriesAccountHash(t *testing.T) {
	const golden = `{"username":"alice","groups":["admins"],"account_hash":"` + hashOfOne + `","iss":"krateo.io","sub":"alice","exp":0,"nbf":0,"iat":0}`
	key := authTimeKey(t)
	opts := authTimeOpts(key, time.Time{})
	opts.AccountHash = jwtutil.NewAccountHash(hashIssuer, "1")
	token, err := jwtutil.CreateToken(opts)
	require.NoError(t, err)
	assert.Equal(t, golden, claimsOf(t, token))

	nfo, err := jwtutil.Validate(&key.PublicKey, token)
	require.NoError(t, err)
	assert.Equal(t, hashOfOne, string(nfo.AccountHash))
	assert.Equal(t, "alice", nfo.Username)
	assert.Equal(t, []string{"admins"}, nfo.Groups)

	claims, err := jwtutil.ValidateClaimsWithKeySource(jwtutil.NewStaticKeySource(&key.PublicKey), token)
	require.NoError(t, err)
	assert.Equal(t, hashOfOne, string(claims.AccountHash))
}

// Without the value, or with one made from an unusable part, the claims are
// byte-identical to those from before the option existed, and it reads back as
// "". The JSON of its UserInfo is unchanged too.
func TestTokenWithoutAccountHashIsUnchanged(t *testing.T) {
	const golden = `{"username":"alice","groups":["admins"],"iss":"krateo.io","sub":"alice","exp":0,"nbf":0,"iat":0}`
	key := authTimeKey(t)
	for name, h := range map[string]jwtutil.AccountHash{
		"not set":          "",
		"an unusable part": jwtutil.NewAccountHash(hashIssuer, ""),
	} {
		t.Run(name, func(t *testing.T) {
			opts := authTimeOpts(key, time.Time{})
			opts.AccountHash = h
			token, err := jwtutil.CreateToken(opts)
			require.NoError(t, err)
			assert.Equal(t, golden, claimsOf(t, token))

			nfo, err := jwtutil.Validate(&key.PublicKey, token)
			require.NoError(t, err)
			assert.Equal(t, jwtutil.AccountHash(""), nfo.AccountHash)

			b, err := json.Marshal(nfo)
			require.NoError(t, err)
			assert.Equal(t, `{"username":"alice","groups":["admins"]}`, string(b))
		})
	}
}

// malformedHashes are strings that aren't 64 lowercase hex characters.
var malformedHashes = map[string]string{
	"upper case":               strings.ToUpper(hashOfOne),
	"one upper-case character": "B" + hashOfOne[1:],
	"one character short":      hashOfOne[1:],
	"one character long":       hashOfOne + "0",
	"not hex at the start":     "g" + hashOfOne[1:],
	"not hex in the middle":    hashOfOne[:32] + "g" + hashOfOne[33:],
	"not hex at the end":       hashOfOne[:63] + "g",
	"a space at the end":       hashOfOne[:63] + " ",
	"a line feed after it":     hashOfOne + "\n",
	"64 bytes, not ASCII":      strings.Repeat("é", 32),
	"with a prefix":            "sha256:" + hashOfOne,
	"only a space":             " ",
}

// CreateToken refuses a value that isn't such a hash.
func TestCreateTokenRefusesMalformedAccountHash(t *testing.T) {
	key := authTimeKey(t)
	for name, v := range malformedHashes {
		t.Run(name, func(t *testing.T) {
			opts := authTimeOpts(key, time.Time{})
			opts.AccountHash = jwtutil.AccountHash(v)
			token, err := jwtutil.CreateToken(opts)
			assert.ErrorContains(t, err, "account hash")
			assert.Empty(t, token)
		})
	}
}

// A signed token whose account_hash is malformed or not a string still
// validates, and the value reads as "".
func TestValidateReadsMalformedAccountHashAsEmpty(t *testing.T) {
	values := map[string]any{
		"an empty string": "",
		"null":            nil,
		"a number":        7,
		"a boolean":       true,
		"a list":          []string{hashOfOne},
		"an object":       map[string]any{"hash": hashOfOne},
	}
	for name, v := range malformedHashes {
		values[name] = v
	}
	key := authTimeKey(t)
	validate := func(t *testing.T, v any) jwtutil.UserInfo {
		t.Helper()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "krateo.io", "sub": "alice", "username": "alice", "groups": []string{"admins"},
			"exp":          time.Now().Add(time.Minute).Unix(),
			"account_hash": v,
		})
		tok.Header["kid"] = "k"
		signed, err := tok.SignedString(key)
		require.NoError(t, err)
		nfo, err := jwtutil.Validate(&key.PublicKey, signed)
		require.NoError(t, err)
		assert.Equal(t, "alice", nfo.Username)
		assert.Equal(t, []string{"admins"}, nfo.Groups)
		return nfo
	}
	for name, v := range values {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, jwtutil.AccountHash(""), validate(t, v).AccountHash)
		})
	}
	// Control: the same token with a well-formed value returns it.
	assert.Equal(t, hashOfOne, string(validate(t, hashOfOne).AccountHash))
}

// Reading a malformed value clears what the variable held before.
func TestAccountHashUnmarshalClearsTheOldValue(t *testing.T) {
	h := jwtutil.AccountHash(hashOfOne)
	require.NoError(t, json.Unmarshal([]byte(`"no hash"`), &h))
	assert.Equal(t, jwtutil.AccountHash(""), h)
}
