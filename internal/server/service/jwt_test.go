package service

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testSigner(t testing.TB) *jwtSigner {
	t.Helper()
	svc, err := New(nil, testJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	return svc.jwt
}

// signRaw signs claims and header entries as given, bypassing the signer's
// policy, so that hostile tokens are well formed and correctly signed.
func signRaw(t testing.TB, method jwt.SigningMethod, key any, header, claims map[string]any) string {
	t.Helper()
	token := jwt.NewWithClaims(method, jwt.MapClaims(claims))
	maps.Copy(token.Header, header)
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// acceptedClaims are what the signer issues; tests spoil one at a time.
func acceptedClaims() map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": JWTIssuer, "aud": []string{JWTAudience}, "sub": "user-1",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"extra": map[string]any{"session_id": "session-1"},
	}
}

func TestSessionTokenFormat(t *testing.T) {
	signer := testSigner(t)
	token, err := signer.sign("user-1", map[string]any{"session_id": "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, err := jwt.NewParser().ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header["alg"] != "HS256" {
		t.Fatalf("header %v", parsed.Header)
	}
	payload := parsed.Claims.(jwt.MapClaims)
	if payload["iss"] != JWTIssuer || !reflect.DeepEqual(payload["aud"], []any{JWTAudience}) || payload["sub"] != "user-1" {
		t.Fatalf("scope or subject: %v", payload)
	}
	iat, _ := payload["iat"].(float64)
	if payload["nbf"] != iat || payload["exp"] != iat+SessionTTL.Seconds() {
		t.Fatalf("times: %v", payload)
	}
	subject, claims, err := signer.verify(token)
	if err != nil || subject != "user-1" || !reflect.DeepEqual(claims, map[string]any{"session_id": "session-1"}) {
		t.Fatalf("verify = %q, %v, %v", subject, claims, err)
	}
}

// main clears its copy of the key once the service holds one.
func TestSignerKeepsItsOwnKey(t *testing.T) {
	key := bytes.Clone(testJWTSecret)
	svc, err := New(nil, key)
	if err != nil {
		t.Fatal(err)
	}
	clear(key)
	token, err := svc.jwt.sign("user-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := testSigner(t).verify(token); err != nil {
		t.Fatalf("token signed after the caller's key was cleared: %v", err)
	}
}

func TestVerifyEnforcesClaims(t *testing.T) {
	signer := testSigner(t)
	if _, _, err := signer.verify(signRaw(t, jwt.SigningMethodHS256, testJWTSecret, nil, acceptedClaims())); err != nil {
		t.Fatalf("unspoiled claims refused: %v", err)
	}
	now := time.Now()
	for name, spoil := range map[string]func(map[string]any){
		"no issuer":        func(c map[string]any) { delete(c, "iss") },
		"foreign issuer":   func(c map[string]any) { c["iss"] = "other-service" },
		"no audience":      func(c map[string]any) { delete(c, "aud") },
		"foreign audience": func(c map[string]any) { c["aud"] = []string{"other-service"} },
		"no subject":       func(c map[string]any) { delete(c, "sub") },
		"empty subject":    func(c map[string]any) { c["sub"] = "" },
		"no expiry":        func(c map[string]any) { delete(c, "exp") },
		"expired":          func(c map[string]any) { c["exp"] = now.Add(-time.Second).Unix() },
		"not yet valid":    func(c map[string]any) { c["nbf"] = now.Add(time.Minute).Unix() },
		"issued in future": func(c map[string]any) { c["iat"] = now.Add(time.Minute).Unix() },
	} {
		claims := acceptedClaims()
		spoil(claims)
		subject, extra, err := signer.verify(signRaw(t, jwt.SigningMethodHS256, testJWTSecret, nil, claims))
		if err == nil || subject != "" || extra != nil {
			t.Errorf("%s: verify = %q, %v, %v", name, subject, extra, err)
		}
	}
}

// Well formed tokens, each refused for one property verify enforces.
func TestVerifyRefusesForgedAndMalformedTokens(t *testing.T) {
	signer := testSigner(t)
	token, err := signer.sign("user-1", map[string]any{"session_id": "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	// A 32-byte MAC leaves two unused bits in its last base64url character.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, token[len(token)-1])
	padded := acceptedClaims()
	padded["pad"] = strings.Repeat("x", maxTokenLen)

	for name, forged := range map[string]string{
		"alg none":            signRaw(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, nil, acceptedClaims()),
		"alg HS512":           signRaw(t, jwt.SigningMethodHS512, testJWTSecret, nil, acceptedClaims()),
		"critical header":     signRaw(t, jwt.SigningMethodHS256, testJWTSecret, map[string]any{"crit": []string{"exp"}}, acceptedClaims()),
		"oversized":           signRaw(t, jwt.SigningMethodHS256, testJWTSecret, nil, padded),
		"noncanonical base64": token[:len(token)-1] + string(alphabet[last+1]),
		"line break":          token + "\n",
		"other key":           signRaw(t, jwt.SigningMethodHS256, bytes.Repeat([]byte("k"), 32), nil, acceptedClaims()),
	} {
		subject, extra, err := signer.verify(forged)
		if err == nil || subject != "" || extra != nil {
			t.Errorf("%s: verify = %q, %v, %v", name, subject, extra, err)
		}
	}
}

func FuzzVerifyToken(f *testing.F) {
	signer := testSigner(f)
	token, err := signer.sign("seed", map[string]any{"session_id": "s"})
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{token, "", "a.b.c", strings.Repeat(".", 16)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if _, _, err := signer.verify(s); err != nil {
			return
		}
		parts := strings.Split(s, ".")
		if len(parts) != 3 {
			t.Fatalf("accepted a token of %d segments", len(parts))
		}
		mac := hmac.New(sha256.New, testJWTSecret)
		mac.Write([]byte(parts[0] + "." + parts[1]))
		if sig, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
			t.Fatal("accepted a token without this key's MAC")
		}
	})
}
