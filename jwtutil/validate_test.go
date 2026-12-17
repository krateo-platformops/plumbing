package jwtutil_test

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/krateo-platformops/plumbing/jwtutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUserInfo(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	const keyID = "test-key-id"

	tests := []struct {
		title            string
		prepare          func() string
		expectErr        bool
		expectedUsername string
		expectedGrp      []string
	}{
		{
			title: "valid token",
			prepare: func() string {
				token, _ := jwtutil.CreateToken(jwtutil.CreateTokenOptions{
					Username:   "alice",
					Groups:     []string{"admin", "dev"},
					Duration:   time.Minute,
					KeyID:      keyID,
					PrivateKey: privateKey,
				})
				return token
			},
			expectErr:        false,
			expectedUsername: "alice",
			expectedGrp:      []string{"admin", "dev"},
		},
		{
			title: "expired token",
			prepare: func() string {
				return signedWithExp(t, privateKey, keyID, time.Now().Add(-time.Minute))
			},
			expectErr: true,
		},
		{
			title: "malformed token",
			prepare: func() string {
				return "not-a-real-token"
			},
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.title, func(t *testing.T) {
			token := tc.prepare()

			user, err := jwtutil.Validate(&privateKey.PublicKey, token)

			if tc.expectErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tc.expectedUsername, user.Username)
			assert.ElementsMatch(t, tc.expectedGrp, user.Groups)
		})
	}
}

// TestValidateRejectsWrongKey ensures a token signed by one keypair does not
// validate against a different public key.
func TestValidateRejectsWrongKey(t *testing.T) {
	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	token, err := jwtutil.CreateToken(jwtutil.CreateTokenOptions{
		Username:   "alice",
		Groups:     []string{"admin"},
		Duration:   time.Minute,
		KeyID:      "kid",
		PrivateKey: signingKey,
	})
	require.NoError(t, err)

	_, err = jwtutil.Validate(&otherKey.PublicKey, token)
	assert.ErrorIs(t, err, jwtutil.ErrTokenInvalid)
}

// signedWithExp signs, with key, a token CreateToken would not mint: its "exp"
// is exp, which may be past, or absent when exp is the zero time.
func signedWithExp(t *testing.T, key *rsa.PrivateKey, kid string, exp time.Time) string {
	t.Helper()

	rc := jwt.RegisteredClaims{Subject: "alice"}
	if !exp.IsZero() {
		rc.ExpiresAt = jwt.NewNumericDate(exp)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwtutil.KrateoClaims{
		UserInfo:         jwtutil.UserInfo{Username: "alice", Groups: []string{"admins"}},
		RegisteredClaims: rc,
	})
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	require.NoError(t, err)
	return s
}

// Every validator requires "exp": a correctly signed token without one would
// never expire.
func TestValidateRequiresExp(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keys := jwtutil.NewStaticKeySource(&key.PublicKey)

	tests := []struct {
		name string
		exp  time.Time
		want error // nil: the token validates
	}{
		{name: "no exp", want: jwtutil.ErrTokenInvalid},
		{name: "exp in the future (control)", exp: time.Now().Add(time.Minute)},
		{name: "exp in the past", exp: time.Now().Add(-time.Minute), want: jwtutil.ErrTokenExpired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tok := signedWithExp(t, key, "k", tc.exp)

			validators := map[string]func() error{
				"Validate": func() error {
					_, err := jwtutil.Validate(&key.PublicKey, tok)
					return err
				},
				"ValidateWithKeySource": func() error {
					_, err := jwtutil.ValidateWithKeySource(keys, tok)
					return err
				},
				"ValidateClaimsWithKeySource": func() error {
					_, err := jwtutil.ValidateClaimsWithKeySource(keys, tok)
					return err
				},
			}
			for name, validate := range validators {
				err := validate()
				if tc.want == nil {
					assert.NoError(t, err, name)
					continue
				}
				assert.ErrorIs(t, err, tc.want, name)
				// A missing exp is the token's fault, never the key source's or an expiry.
				if errors.Is(tc.want, jwtutil.ErrTokenInvalid) {
					assert.NotErrorIs(t, err, jwtutil.ErrTokenExpired, name)
					assert.NotErrorIs(t, err, jwtutil.ErrKeyUnavailable, name)
				}
			}
		})
	}
}

// A token that would be born expired or without a lifetime is not minted.
func TestCreateTokenDuration(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	tests := []struct {
		name     string
		duration time.Duration
		wantErr  bool
	}{
		{name: "zero", duration: 0, wantErr: true},
		{name: "negative", duration: -time.Minute, wantErr: true},
		{name: "positive", duration: time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := jwtutil.CreateToken(jwtutil.CreateTokenOptions{
				Username: "alice", Duration: tc.duration, KeyID: "k", PrivateKey: key,
			})
			if tc.wantErr {
				assert.Error(t, err)
				assert.Empty(t, tok)
				return
			}
			require.NoError(t, err)
			_, err = jwtutil.Validate(&key.PublicKey, tok)
			assert.NoError(t, err)
		})
	}
}

// Only RS256 validates: a token signed with the right key by another RSA
// method, or by another family, is the token's fault (ErrTokenInvalid), never
// the key source's.
func TestValidateAcceptsRS256Only(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keys := jwtutil.NewStaticKeySource(&key.PublicKey)

	tests := []struct {
		name   string
		method jwt.SigningMethod
		key    any
		want   error // nil: the token validates
	}{
		{name: "RS256 (control)", method: jwt.SigningMethodRS256, key: key},
		{name: "RS384", method: jwt.SigningMethodRS384, key: key, want: jwtutil.ErrTokenInvalid},
		{name: "RS512", method: jwt.SigningMethodRS512, key: key, want: jwtutil.ErrTokenInvalid},
		{name: "PS256", method: jwt.SigningMethodPS256, key: key, want: jwtutil.ErrTokenInvalid},
		{name: "HS256", method: jwt.SigningMethodHS256, key: []byte("secret"), want: jwtutil.ErrTokenInvalid},
		{name: "none", method: jwt.SigningMethodNone, key: jwt.UnsafeAllowNoneSignatureType, want: jwtutil.ErrTokenInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tok := jwt.NewWithClaims(tc.method, jwtutil.KrateoClaims{
				UserInfo:         jwtutil.UserInfo{Username: "alice", Groups: []string{"admins"}},
				RegisteredClaims: jwt.RegisteredClaims{Subject: "alice", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))},
			})
			tok.Header["kid"] = "k"
			s, err := tok.SignedString(tc.key)
			require.NoError(t, err)

			_, err = jwtutil.ValidateWithKeySource(keys, s)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
			assert.NotErrorIs(t, err, jwtutil.ErrKeyUnavailable)
			_, err = jwtutil.Validate(&key.PublicKey, s)
			assert.ErrorIs(t, err, tc.want)
		})
	}
}
