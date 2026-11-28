package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/unluckythoughts/go-microservice/v2/tools/web"
	"github.com/unluckythoughts/go-microservice/v2/utils"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

const (
	appleIssuer         = "https://appleid.apple.com"
	appleAuthURL        = "https://appleid.apple.com/auth/authorize"
	appleTokenURL       = "https://appleid.apple.com/auth/token"
	appleKeysURL        = "https://appleid.apple.com/auth/keys"
	appleSecretTTL      = 5 * time.Minute
	appleKeysCacheTTL   = time.Hour
	appleKeysMinRefetch = time.Minute
)

// appleOAuth holds the Sign in with Apple configuration and a cache of Apple's public keys.
type appleOAuth struct {
	teamID     string
	clientID   string
	keyID      string
	privateKey *ecdsa.PrivateKey

	tokenURL   string
	keysURL    string
	httpClient *http.Client

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

// appleIDTokenClaims are the claims of the id_token issued by Apple.
type appleIDTokenClaims struct {
	jwt.RegisteredClaims
	Email          string `json:"email"`
	EmailVerified  any    `json:"email_verified"`   // Apple sends either a bool or "true"/"false"
	IsPrivateEmail any    `json:"is_private_email"` // same as above
	Nonce          string `json:"nonce"`
}

func appleBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true"
	}
	return false
}

func newAppleOAuth(teamID, clientID, keyID, privateKeyPEM string) (*appleOAuth, error) {
	// Allow keys supplied via env vars with escaped newlines
	privateKeyPEM = strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
	key, err := jwt.ParseECPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("invalid apple private key: %w", err)
	}

	return &appleOAuth{
		teamID:     teamID,
		clientID:   clientID,
		keyID:      keyID,
		privateKey: key,
		tokenURL:   appleTokenURL,
		keysURL:    appleKeysURL,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

// clientSecret builds the short-lived ES256 JWT Apple expects as the client_secret.
func (a *appleOAuth) clientSecret() (string, error) {
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
		Issuer:    a.teamID,
		Subject:   a.clientID,
		Audience:  jwt.ClaimStrings{appleIssuer},
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(appleSecretTTL)),
	})
	token.Header["kid"] = a.keyID
	return token.SignedString(a.privateKey)
}

// fetchKeys downloads Apple's JWKS and replaces the cached keys.
func (a *appleOAuth) fetchKeys(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.keysURL, nil)
	if err != nil {
		return err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch apple keys: %s", resp.Status)
	}

	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return err
	}

	keys := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		e, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(n),
			E: int(new(big.Int).SetBytes(e).Int64()),
		}
	}

	a.mu.Lock()
	a.keys = keys
	a.fetchedAt = time.Now()
	a.mu.Unlock()
	return nil
}

// publicKey returns Apple's key for kid, refreshing the cache when it is stale or the kid is unknown.
func (a *appleOAuth) publicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.RLock()
	key, ok := a.keys[kid]
	age := time.Since(a.fetchedAt)
	a.mu.RUnlock()

	if ok && age < appleKeysCacheTTL {
		return key, nil
	}
	if !ok && age < appleKeysMinRefetch && a.keys != nil {
		return nil, fmt.Errorf("unknown apple key id %q", kid)
	}

	if err := a.fetchKeys(ctx); err != nil {
		if ok {
			return key, nil // fall back to the stale key
		}
		return nil, err
	}

	a.mu.RLock()
	key, ok = a.keys[kid]
	a.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown apple key id %q", kid)
	}
	return key, nil
}

// verifyIDToken validates the signature and standard claims of an Apple id_token.
func (a *appleOAuth) verifyIDToken(ctx context.Context, idToken, nonce string) (*appleIDTokenClaims, error) {
	claims := &appleIDTokenClaims{}
	_, err := jwt.ParseWithClaims(idToken, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return a.publicKey(ctx, kid)
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithIssuer(appleIssuer),
		jwt.WithAudience(a.clientID),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, err
	}
	if claims.Subject == "" {
		return nil, errors.New("apple id_token has no subject")
	}
	if nonce != "" && claims.Nonce != nonce {
		return nil, errors.New("apple id_token nonce mismatch")
	}
	return claims, nil
}

// exchange trades an authorization code for tokens and returns the verified id_token claims.
func (a *appleOAuth) exchange(ctx context.Context, code, redirectURI, nonce string) (*oauth2.Token, *appleIDTokenClaims, error) {
	secret, err := a.clientSecret()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create apple client secret: %w", err)
	}

	cfg := oauth2.Config{
		ClientID:     a.clientID,
		ClientSecret: secret,
		RedirectURL:  redirectURI,
		Endpoint: oauth2.Endpoint{
			AuthURL:   appleAuthURL,
			TokenURL:  a.tokenURL,
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}

	ctx = context.WithValue(ctx, oauth2.HTTPClient, a.httpClient)
	token, err := cfg.Exchange(ctx, code)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to exchange code for token: %w", err)
	}

	idToken, _ := token.Extra("id_token").(string)
	if idToken == "" {
		return nil, nil, errors.New("apple token response has no id_token")
	}

	claims, err := a.verifyIDToken(ctx, idToken, nonce)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid apple id_token: %w", err)
	}
	return token, claims, nil
}

// GetUserByAppleID retrieves a user by their Apple subject identifier
func (s *Service) GetUserByAppleID(appleID string) (*User, error) {
	var user User
	err := s.db.Where("apple_id = ?", appleID).First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("user not found")
		}
		return nil, err
	}
	utils.ClearValues(&user, "Password", "GoogleID", "AppleID")
	return &user, nil
}

// AppleOAuthLogin handles Sign in with Apple authentication.
// The client sends the authorization code it received from Apple; the server exchanges it,
// verifies the returned id_token and logs the user in, creating the account on first sign-in.
func (s *Service) AppleOAuthLogin(r web.Request) (any, error) {
	if s.appleOAuth == nil {
		return nil, web.NewError(http.StatusNotImplemented, errors.New("apple sign in is not configured"))
	}

	oauthReq := &AppleOAuthRequest{}
	if err := r.GetValidatedBody(oauthReq); err != nil {
		return nil, web.NewError(http.StatusBadRequest, err)
	}

	token, claims, err := s.appleOAuth.exchange(r.GetContext(), oauthReq.Code, oauthReq.RedirectURI, oauthReq.Nonce)
	if err != nil {
		return nil, web.NewError(http.StatusUnauthorized, err)
	}

	user, err := s.GetUserByAppleID(claims.Subject)
	if err == nil {
		if token.RefreshToken != "" {
			if err := s.db.Model(&User{}).Where("id = ?", user.ID).
				Update("apple_refresh_token", token.RefreshToken).Error; err != nil {
				return nil, web.NewError(http.StatusInternalServerError, fmt.Errorf("failed to update apple token: %w", err))
			}
		}
		return s.getAuthResponse(r.GetContext(), user)
	}

	if claims.Email == "" {
		return nil, web.NewError(http.StatusBadRequest, errors.New("apple account has no email; request the email scope"))
	}
	emailVerified := appleBool(claims.EmailVerified)

	// Link to an existing account with the same Apple-verified email
	if emailVerified {
		if existing, err := s.GetUserByEmail(claims.Email); err == nil {
			updates := map[string]any{"apple_id": claims.Subject, "email_verified": true}
			if token.RefreshToken != "" {
				updates["apple_refresh_token"] = token.RefreshToken
			}
			if err := s.db.Model(&User{}).Where("id = ?", existing.ID).Updates(updates).Error; err != nil {
				return nil, web.NewError(http.StatusInternalServerError, fmt.Errorf("failed to link apple account: %w", err))
			}
			return s.getAuthResponse(r.GetContext(), existing)
		}
	}

	// Apple only shares the user's name on the very first authorization, so the client must forward it
	name := strings.TrimSpace(oauthReq.Name)
	if name == "" {
		name = strings.SplitN(claims.Email, "@", 2)[0]
	}

	user = &User{
		Name:              name,
		Email:             claims.Email,
		EmailVerified:     emailVerified,
		AppleID:           claims.Subject,
		AppleRefreshToken: token.RefreshToken,
		Role:              getFirstKey(s.userRoles),
	}
	if err := s.CreateUser(user); err != nil {
		return nil, web.NewError(http.StatusInternalServerError, fmt.Errorf("failed to create user: %w", err))
	}

	return s.getAuthResponse(r.GetContext(), user)
}
