package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/unluckythoughts/go-microservice/v2/tools/web"
)

const invalidTokenPrefix = "invalid_token:"

// hashToken returns the SHA-256 hex digest of a JWT, used as the expiry_tokens primary key.
func hashToken(tokenString string) string {
	sum := sha256.Sum256([]byte(tokenString))
	return hex.EncodeToString(sum[:])
}

// invalidateToken records the given JWT so it is rejected until it naturally expires.
// The token hash is saved in the expiry_tokens table and, when a cache is configured,
// the token is also added to Redis. It is a no-op when the token is invalid or already expired.
func (s *Service) invalidateToken(tokenString string) error {
	if tokenString == "" {
		return nil
	}

	token, err := web.ParseJWT(s.jwtKey, tokenString,
		jwt.WithIssuer(s.jwtIssuer),
		jwt.WithAudience(s.jwtAudience),
	)
	if err != nil || !token.Valid {
		return nil
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil
	}

	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil
	}

	ttl := time.Until(exp.Time)
	if ttl <= 0 {
		return nil // already expired — nothing to invalidate
	}

	if err := s.TokenExpired(hashToken(tokenString), exp.Time); err != nil {
		return fmt.Errorf("failed to save expired token: %w", err)
	}

	if s.cache != nil {
		key := fmt.Sprintf("%s%s", invalidTokenPrefix, tokenString)
		if err := s.cache.SetEX(context.Background(), key, "1", ttl).Err(); err != nil {
			return fmt.Errorf("failed to cache expired token: %w", err)
		}
	}

	return nil
}

// isTokenInvalidated reports whether the token was explicitly invalidated (e.g. on logout).
// Redis is checked first when configured; otherwise the expiry_tokens table is consulted.
func (s *Service) isTokenInvalidated(tokenString string) (bool, error) {
	if tokenString == "" {
		return false, nil
	}

	if s.cache != nil {
		key := fmt.Sprintf("%s%s", invalidTokenPrefix, tokenString)
		if exists, err := s.cache.Exists(context.Background(), key).Result(); err == nil && exists > 0 {
			return true, nil
		}
	}

	return s.IsTokenExpired(hashToken(tokenString))
}
