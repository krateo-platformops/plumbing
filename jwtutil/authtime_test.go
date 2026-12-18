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

// CreateToken won't vouch for an authentication that hasn't happened: later
// than now plus the 5s leeway, or later than the token's own iat.
func TestCreateTokenRefusesAnAuthTimeFromTheFuture(t *testing.T) {
	key := authTimeKey(t)
	for name, tc := range map[string]struct {
		at      time.Time
		refused bool
	}{
		"control: a minute ago":                {time.Now().Add(-time.Minute), false},
		"control: now":                         {time.Now().Add(-time.Second), false},
		"after iat, inside the leeway":         {time.Now().Add(3 * time.Second), true},
		"after iat, just past the leeway":      {time.Now().Add(7 * time.Second), true},
		"far in the future":                    {time.Now().Add(time.Hour), true},
		"control: the zero time leaves it out": {time.Time{}, false},
	} {
		_, err := jwtutil.CreateToken(authTimeOpts(key, tc.at))
		if tc.refused {
			assert.Error(t, err, name)
		} else {
			assert.NoError(t, err, name)
		}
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

// A validated token never has an auth_time after its iat. The tokens below are
// correctly signed (the control parses them with the raw JWT library), so only
// the validator's own check refuses them.
func TestValidateRefusesAnAuthTimeAfterIat(t *testing.T) {
	key := authTimeKey(t)
	keys := jwtutil.NewStaticKeySource(&key.PublicKey)
	iat := time.Now().Add(-time.Minute)
	for name, tc := range map[string]struct {
		token   string
		refused bool
	}{
		"control: auth_time before iat": {signedAuthTime(t, key, iat, iat.Add(-time.Hour)), false},
		"control: auth_time == iat":     {signedAuthTime(t, key, iat, iat), false},
		"auth_time after iat":           {signedAuthTime(t, key, iat, iat.Add(10*time.Second)), true},
		"auth_time long after iat":      {signedAuthTime(t, key, iat, iat.Add(time.Hour)), true},
		"auth_time with no iat":         {signedAuthTime(t, key, time.Time{}, iat), true},
	} {
		_, rawErr := jwt.Parse(tc.token, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
		require.NoError(t, rawErr, "%s: the signature and exp are good", name)

		_, err := jwtutil.ValidateClaimsWithKeySource(keys, tc.token)
		if tc.refused {
			assert.ErrorIs(t, err, jwtutil.ErrTokenInvalid, name)
		} else {
			assert.NoError(t, err, name)
		}
		_, err = jwtutil.Validate(&key.PublicKey, tc.token)
		assert.Equal(t, tc.refused, err != nil, "%s: Validate agrees", name)
	}
}
