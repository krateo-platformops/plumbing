package jwtutil_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/krateo-platformops/plumbing/jwtutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func authTimeKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

func authTimeOpts(key *rsa.PrivateKey, at time.Time) jwtutil.CreateTokenOptions {
	return jwtutil.CreateTokenOptions{Username: "alice", Groups: []string{"admins"}, Duration: time.Minute,
		KeyID: "k", PrivateKey: key, AuthTime: at}
}

// claimsOf returns the token's claims exactly as signed, with the three
// time-dependent numbers (exp, nbf, iat) replaced by 0, so it can be compared
// to a literal.
func claimsOf(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	return regexp.MustCompile(`"(exp|nbf|iat)":\d+`).ReplaceAllString(string(raw), `"$1":0`)
}

// With no AuthTime the claims are byte-identical to what CreateToken signed
// before the option existed: no auth_time, no other change. This is the golden
// payload of a token minted by v1.144.0.
func TestCreateTokenWithoutAuthTimeIsUnchanged(t *testing.T) {
	const golden = `{"username":"alice","groups":["admins"],"iss":"krateo.io","sub":"alice","exp":0,"nbf":0,"iat":0}`
	key := authTimeKey(t)
	token, err := jwtutil.CreateToken(authTimeOpts(key, time.Time{}))
	require.NoError(t, err)
	assert.Equal(t, golden, claimsOf(t, token))

	claims, err := jwtutil.ValidateClaimsWithKeySource(jwtutil.NewStaticKeySource(&key.PublicKey), token)
	require.NoError(t, err)
	assert.Nil(t, claims.AuthTime, "an ordinary token carries no auth_time")
}

// A set AuthTime is signed as the OIDC auth_time claim, in whole seconds, and
// comes back through the validator.
func TestCreateTokenCarriesAuthTime(t *testing.T) {
	key := authTimeKey(t)
	at := time.Now().Add(-3 * time.Minute).Truncate(time.Second)
	token, err := jwtutil.CreateToken(authTimeOpts(key, at.Add(123*time.Millisecond)))
	require.NoError(t, err)
	assert.Regexp(t, `"auth_time":`+strconv.FormatInt(at.Unix(), 10)+`[,}]`, claimsOf(t, token))

	claims, err := jwtutil.ValidateClaimsWithKeySource(jwtutil.NewStaticKeySource(&key.PublicKey), token)
	require.NoError(t, err, "round trip")
	require.NotNil(t, claims.AuthTime)
	assert.Equal(t, at.Unix(), claims.AuthTime.Unix())
	assert.True(t, claims.AuthTime.Before(claims.IssuedAt.Time), "auth_time is not iat")
	assert.Equal(t, "alice", claims.Username, "the other claims are unchanged")
	assert.Equal(t, []string{"admins"}, claims.Groups)

	// Controls: authenticating just now is fine (auth_time == iat).
	_, err = jwtutil.CreateToken(authTimeOpts(key, time.Now().Add(-time.Second)))
	assert.NoError(t, err)
}

// CreateToken accepts an AuthTime up to the 5s leeway after the token's own
// iat (clock skew between the identity provider and authn), and refuses a later
// one. Each case's time is a function of the `now` taken in its own subtest.
// The boundary is checked exactly on the validator's side, where iat is known;
// here iat is taken inside CreateToken, so the refusals sit a margin past it.
func TestCreateTokenAuthTimeSkew(t *testing.T) {
	key := authTimeKey(t)
	for name, tc := range map[string]struct {
		at      func(now time.Time) time.Time
		refused bool
	}{
		"control: a minute ago":                {func(n time.Time) time.Time { return n.Add(-time.Minute) }, false},
		"control: a second ago":                {func(n time.Time) time.Time { return n.Add(-time.Second) }, false},
		"3s of skew is accepted":               {func(n time.Time) time.Time { return n.Add(3 * time.Second) }, false},
		"control: at +5s is accepted":          {func(n time.Time) time.Time { return n.Add(5 * time.Second) }, false},
		"7s ahead is refused":                  {func(n time.Time) time.Time { return n.Add(7 * time.Second) }, true},
		"far in the future is refused":         {func(n time.Time) time.Time { return n.Add(time.Hour) }, true},
		"control: the zero time leaves it out": {func(time.Time) time.Time { return time.Time{} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			token, err := jwtutil.CreateToken(authTimeOpts(key, tc.at(now)))
			if tc.refused {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			// Never clamped or rewritten: the claim is the value given, in whole seconds.
			if at := tc.at(now); !at.IsZero() {
				assert.Contains(t, claimsOf(t, token), `"auth_time":`+strconv.FormatInt(at.Unix(), 10))
			}
		})
	}
}

// signedAuthTime signs a token CreateToken would not mint: auth_time and iat as
// given (a zero iat leaves it out).
func signedAuthTime(t *testing.T, key *rsa.PrivateKey, iat, authTime time.Time) string {
	t.Helper()
	rc := jwt.RegisteredClaims{Subject: "alice", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}
	if !iat.IsZero() {
		rc.IssuedAt = jwt.NewNumericDate(iat)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwtutil.KrateoClaims{
		UserInfo:         jwtutil.UserInfo{Username: "alice"},
		RegisteredClaims: rc,
		AuthTime:         jwt.NewNumericDate(authTime),
	})
	tok.Header["kid"] = "k"
	s, err := tok.SignedString(key)
	require.NoError(t, err)
	return s
}

// A validated token's auth_time is at most the 5s leeway after its iat. The
// tokens below are correctly signed (the control parses them with the raw JWT
// library), so only the validator's own check refuses them. Every token is
// signed inside its subtest, from the `now` taken there.
func TestValidateAuthTimeSkew(t *testing.T) {
	key := authTimeKey(t)
	keys := jwtutil.NewStaticKeySource(&key.PublicKey)
	iatOf := func(now time.Time) time.Time { return now.Add(-time.Minute) }
	after := func(d time.Duration) func(time.Time) time.Time {
		return func(n time.Time) time.Time { return iatOf(n).Add(d) }
	}
	noIat := func(time.Time) time.Time { return time.Time{} }
	for name, tc := range map[string]struct {
		iat, authTime func(now time.Time) time.Time
		refused       bool
	}{
		"control: an hour before iat": {iatOf, after(-time.Hour), false},
		"control: auth_time == iat":   {iatOf, after(0), false},
		"3s of skew is accepted":      {iatOf, after(3 * time.Second), false},
		"control: exactly +5s":        {iatOf, after(5 * time.Second), false},
		"6s is refused":               {iatOf, after(6 * time.Second), true},
		"an hour after is refused":    {iatOf, after(time.Hour), true},
		"auth_time with no iat":       {noIat, iatOf, true},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			token := signedAuthTime(t, key, tc.iat(now), tc.authTime(now))
			_, rawErr := jwt.Parse(token, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
			require.NoError(t, rawErr, "the signature and exp are good")

			claims, err := jwtutil.ValidateClaimsWithKeySource(keys, token)
			if tc.refused {
				assert.ErrorIs(t, err, jwtutil.ErrTokenInvalid)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.authTime(now).Unix(), claims.AuthTime.Unix(), "returned as signed")
			}
			_, err = jwtutil.Validate(&key.PublicKey, token)
			assert.Equal(t, tc.refused, err != nil, "Validate agrees")
		})
	}
}
