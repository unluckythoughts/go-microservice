package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type fakeApple struct {
	server   *httptest.Server
	rsaKey   *rsa.PrivateKey
	clientID string
	claims   jwt.MapClaims
}

func newFakeApple(t *testing.T, clientID string, ecPub *ecdsa.PublicKey) *fakeApple {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeApple{rsaKey: rsaKey, clientID: clientID}

	mux := http.NewServeMux()
	mux.HandleFunc("/auth/keys", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "test-kid", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/auth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("code") != "good-code" || r.Form.Get("client_id") != clientID {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		// Verify the generated client_secret is signed by the configured key
		secret := &jwt.RegisteredClaims{}
		if _, err := jwt.ParseWithClaims(r.Form.Get("client_secret"), secret,
			func(*jwt.Token) (any, error) { return ecPub, nil },
			jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience(appleIssuer)); err != nil || secret.Subject != clientID {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, f.claims)
		tok.Header["kid"] = "test-kid"
		idToken, _ := tok.SignedString(rsaKey)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "token_type": "Bearer", "expires_in": 3600,
			"refresh_token": "rt", "id_token": idToken,
		})
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func newTestAppleOAuth(t *testing.T) (*appleOAuth, *fakeApple) {
	t.Helper()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	a, err := newAppleOAuth("TEAM123", "com.example.app", "KEY123", keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeApple(t, a.clientID, &ecKey.PublicKey)
	a.tokenURL = f.server.URL + "/auth/token"
	a.keysURL = f.server.URL + "/auth/keys"
	return a, f
}

func validClaims(aud string) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": appleIssuer, "aud": aud, "sub": "apple-user-1",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		"email": "user@example.com", "email_verified": "true", "nonce": "n1",
	}
}

func TestAppleExchangeSuccess(t *testing.T) {
	a, f := newTestAppleOAuth(t)
	f.claims = validClaims(a.clientID)

	token, claims, err := a.exchange(context.Background(), "good-code", "", "n1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if claims.Subject != "apple-user-1" || claims.Email != "user@example.com" || !appleBool(claims.EmailVerified) {
		t.Errorf("unexpected claims: %+v", claims)
	}
	if token.RefreshToken != "rt" {
		t.Errorf("refresh token = %q, want rt", token.RefreshToken)
	}
}

func TestAppleExchangeRejects(t *testing.T) {
	tests := []struct {
		name   string
		code   string
		nonce  string
		mutate func(jwt.MapClaims)
	}{
		{"bad code", "bad-code", "", nil},
		{"wrong audience", "good-code", "", func(c jwt.MapClaims) { c["aud"] = "other.app" }},
		{"wrong issuer", "good-code", "", func(c jwt.MapClaims) { c["iss"] = "https://evil.example" }},
		{"expired", "good-code", "", func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }},
		{"nonce mismatch", "good-code", "other", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, f := newTestAppleOAuth(t)
			f.claims = validClaims(a.clientID)
			if tt.mutate != nil {
				tt.mutate(f.claims)
			}
			if _, _, err := a.exchange(context.Background(), tt.code, "", tt.nonce); err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}

func TestAppleRejectsTokenSignedByUnknownKey(t *testing.T) {
	a, _ := newTestAppleOAuth(t)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, validClaims(a.clientID))
	tok.Header["kid"] = "test-kid"
	forged, _ := tok.SignedString(other)

	if _, err := a.verifyIDToken(context.Background(), forged, ""); err == nil {
		t.Error("expected signature verification to fail")
	}
}

func TestNewAppleOAuthEscapedNewlines(t *testing.T) {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	escaped := ""
	for _, r := range keyPEM {
		if r == '\n' {
			escaped += `\n`
		} else {
			escaped += string(r)
		}
	}
	if _, err := newAppleOAuth("T", "C", "K", escaped); err != nil {
		t.Errorf("expected escaped PEM to parse: %v", err)
	}
	if _, err := newAppleOAuth("T", "C", "K", "not a key"); err == nil {
		t.Error("expected invalid key error")
	}
}
