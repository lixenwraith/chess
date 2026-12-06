package service

import (
	"bytes"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// maxTokenLen bounds a presented token before any decoding.
const maxTokenLen = 16 * 1024

var errMalformedToken = errors.New("malformed session token")

// sessionClaims nests application claims under "extra", where they cannot
// overwrite the registered ones.
type sessionClaims struct {
	jwt.RegisteredClaims
	Extra map[string]any `json:"extra,omitempty"`
}

// jwtSigner signs and verifies the HS256 session tokens of one issuer and
// audience. It is immutable, so every request shares one.
type jwtSigner struct {
	key      []byte
	issuer   string
	audience string
	lifetime time.Duration
	parser   *jwt.Parser
}

func newJWTSigner(key []byte, issuer, audience string, lifetime time.Duration) (*jwtSigner, error) {
	if len(key) < 32 {
		return nil, errors.New("JWT secret must be at least 32 bytes")
	}
	return &jwtSigner{
		key:      bytes.Clone(key),
		issuer:   issuer,
		audience: audience,
		lifetime: lifetime,
		// No leeway: this process mints and verifies, so no clocks disagree.
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
			jwt.WithIssuer(issuer), jwt.WithAudience(audience),
			jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithStrictDecoding(),
		),
	}, nil
}

func (j *jwtSigner) sign(subject string, claims map[string]any) (string, error) {
	if subject == "" {
		return "", errors.New("session token needs a subject")
	}
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.issuer,
			Subject:   subject,
			Audience:  jwt.ClaimStrings{j.audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(j.lifetime)),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
		Extra: claims,
	}).SignedString(j.key)
}

// verify returns a valid token's subject and application claims. A critical
// header extension cannot be honored, so it is refused.
func (j *jwtSigner) verify(token string) (string, map[string]any, error) {
	if len(token) > maxTokenLen {
		return "", nil, errMalformedToken
	}
	claims := &sessionClaims{}
	if _, err := j.parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Header["crit"]; ok {
			return nil, errMalformedToken
		}
		return j.key, nil
	}); err != nil {
		return "", nil, err
	}
	if claims.Subject == "" {
		return "", nil, errors.New("session token has no subject")
	}
	return claims.Subject, claims.Extra, nil
}
