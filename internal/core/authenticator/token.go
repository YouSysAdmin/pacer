// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package authenticator

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

// Claims is the minimal session payload.
//
// Email is the address the user signed in with. For SSO that is the
// IdP's current value, which can differ from the stored user row.
// RefreshVersion must equal the user's, so raising it there ends every
// session issued before.
type Claims struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`

	// Method is the sign-in method, MethodLocal or MethodOIDC. Empty in
	// tokens of older versions.
	Method string `json:"method"`

	RefreshVersion int       `json:"refresh_version"`
	Expiry         time.Time `json:"expiry"`
}

// Issuer + Audience pin session JWTs to this app. If the same
// auth.jwt_secret is ever reused for a sibling service (or by an
// operator who confused two installs), a token minted by the other
// side won't validate here - the iss/aud strings won't match.
// Constants instead of config knobs because the cookie never leaves
// this process. Nothing else should produce tokens with these
// markers.
const (
	jwtIssuer   = "pacer"
	jwtAudience = "pacer-session"
)

// Sign-in methods of a session.
const (
	MethodLocal = "local"
	MethodOIDC  = "oidc"
)

// CreateToken signs a session JWT for the given user.
// TTL is the lifetime. A sensible value is 12h-24h for an operator console.
// The secret comes from auth.jwt_secret in YAML (HS256).
func CreateToken(secret, method, userID, email string, refreshVersion int, ttl time.Duration) (string, error) {
	if secret == "" {
		return "", errors.New("jwt secret not configured")
	}

	now := time.Now()
	claims := jwt.MapClaims{
		"user_id": userID,
		"email":   email,
		"rv":      refreshVersion,
		"am":      method,
		"iss":     jwtIssuer,
		"aud":     jwtAudience,
		"iat":     now.Unix(),
		"nbf":     now.Unix(),
		"exp":     now.Add(ttl).Unix(),
	}
	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	return t.SignedString([]byte(secret))
}

// ParseToken verifies the HMAC signature and returns the embedded claims.
// Expired or malformed tokens fail with a clear error so the caller can write a 401.
//
// Validates iss/aud against the constants above so a token minted
// for a sibling service that happens to share auth.jwt_secret can't
// be replayed here. jwt/v4 doesn't expose WithIssuer/WithAudience
// parser options (those are in v5), so the check runs after Parse
// against the MapClaims.
func ParseToken(secret, raw string) (*Claims, error) {
	if raw == "" {
		return nil, errors.New("empty token")
	}

	if secret == "" {
		return nil, errors.New("jwt secret not configured")
	}

	parsed, err := jwt.Parse(raw, func(t *jwt.Token) (any, error) {
		// Pin to HS256 specifically so a token signed with a different
		// HMAC variant (HS384/HS512) against the same secret cannot be replayed.
		// The library accepts any HMAC by default.
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}

		return []byte(secret), nil
	})
	if err != nil {
		return nil, err
	}

	if !parsed.Valid {
		return nil, errors.New("invalid token")
	}

	mc, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("invalid token claims")
	}

	if !mc.VerifyIssuer(jwtIssuer, true) {
		return nil, errors.New("invalid token issuer")
	}

	// VerifyAudience accepts a string OR []string in the claim and
	// compares case-sensitively. We only ever issue a single audience
	// value, but VerifyAudience handles both shapes correctly so a
	// future v5 migration.
	if !mc.VerifyAudience(jwtAudience, true) {
		return nil, errors.New("invalid token audience")
	}

	uid, _ := mc["user_id"].(string)
	email, _ := mc["email"].(string)
	method, _ := mc["am"].(string)
	if uid == "" {
		return nil, errors.New("invalid token user_id")
	}

	// Tokens minted before the claim existed read as version 0.
	rv, _ := mc["rv"].(float64)

	expRaw, ok := mc["exp"].(float64)
	if !ok {
		return nil, errors.New("invalid token exp")
	}

	if time.Now().Unix() > int64(expRaw) {
		return nil, errors.New("token expired")
	}

	return &Claims{
		UserID:         uid,
		Email:          email,
		Method:         method,
		RefreshVersion: int(rv),
		Expiry:         time.Unix(int64(expRaw), 0),
	}, nil
}
