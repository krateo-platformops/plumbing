package jwtutil_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/krateo-platformops/plumbing/jwtutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The methods are signed as a list and come back through the validator; the rest
// of the token is what it was.
func TestCreateTokenCarriesAuthenticationMethods(t *testing.T) {
	const golden = `{"username":"alice","groups":["admins"],"iss":"krateo.io","sub":"alice","exp":0,"nbf":0,"iat":0,"authentication_methods":["password","otp"]}`
	key := authTimeKey(t)
	opts := authTimeOpts(key, time.Time{})
	opts.AuthenticationMethods = []string{"password", "otp"}
	token, err := jwtutil.CreateToken(opts)
	require.NoError(t, err)
	assert.Equal(t, golden, claimsOf(t, token))

	claims, err := jwtutil.ValidateClaimsWithKeySource(jwtutil.NewStaticKeySource(&key.PublicKey), token)
	require.NoError(t, err)
	got := claims.AuthenticationMethods
	assert.Equal(t, []string{"password", "otp"}, got.Methods())
	assert.False(t, got.Unreadable())
	assert.False(t, got.IsZero())
	got.Methods()[0] = "changed"
	assert.Equal(t, []string{"password", "otp"}, got.Methods(), "the caller's copy is its own")

	opts.AuthenticationMethods = []string{"password", ""}
	_, err = jwtutil.CreateToken(opts)
	assert.Error(t, err)
}

// A missing claim, one that can be read and one that can't are three cases, and
// none of them makes a token invalid.
func TestAuthenticationMethodsNeverRefuseAToken(t *testing.T) {
	key := authTimeKey(t)
	for _, tc := range []struct {
		name       string
		claim      string // JSON; "" leaves it out
		methods    []string
		unreadable bool
	}{
		{name: "missing"},
		{name: "null", claim: `null`},
		{name: "a list", claim: `["otp"]`, methods: []string{"otp"}},
		{name: "a name nobody knows", claim: `["otp","palm"]`, methods: []string{"otp", "palm"}},
		{name: "an empty list", claim: `[]`, unreadable: true},
		{name: "a string", claim: `"otp"`, unreadable: true},
		{name: "a number", claim: `7`, unreadable: true},
		{name: "an object", claim: `{"otp":true}`, unreadable: true},
		{name: "a list with a number", claim: `["otp",7]`, unreadable: true},
		{name: "a list with a null", claim: `["otp",null]`, unreadable: true},
		{name: "a list with an empty name", claim: `["otp",""]`, unreadable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			c := jwt.MapClaims{"username": "alice", "groups": []string{"admins"}, "iss": "krateo.io", "sub": "alice",
				"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Minute).Unix()}
			if tc.claim != "" {
				c["authentication_methods"] = json.RawMessage(tc.claim)
			}
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
			tok.Header["kid"] = "k"
			signed, err := tok.SignedString(key)
			require.NoError(t, err)

			keys := jwtutil.NewStaticKeySource(&key.PublicKey)
			claims, err := jwtutil.ValidateClaimsWithKeySource(keys, signed)
			require.NoError(t, err)
			assert.Equal(t, "alice", claims.Username)
			assert.Equal(t, tc.methods, claims.AuthenticationMethods.Methods())
			assert.Equal(t, tc.unreadable, claims.AuthenticationMethods.Unreadable())
			assert.Equal(t, tc.methods == nil && !tc.unreadable, claims.AuthenticationMethods.IsZero())

			user, err := jwtutil.ValidateWithKeySource(keys, signed)
			require.NoError(t, err)
			assert.Equal(t, []string{"admins"}, user.Groups)
		})
	}
}
