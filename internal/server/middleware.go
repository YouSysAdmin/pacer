// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"log/slog"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/authenticator"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/core/response"
	authdomain "github.com/yousysadmin/pacer/internal/domain/auth"
)

// requireAuth gates protected /api/* routes on a valid session
// cookie.
// No-op when auth.disabled=true.
// Webhook + runner callbacks are HMAC-only and aren't wrapped
// with this middleware regardless.
//
// The middleware also writes the resolved *user.User into
// c.Locals(authdomain.UserLocalKey) so handlers (e.g. /api/auth/me)
// can pull it without a second DB read.
//
// AUTHORIZATION TIER: v1 is "in or out". Every authenticated,
// non-disabled user has full access to every protected route. The
// User.Role + User.SuperUser fields exist on the model + table for
// forward-compat (so the schema doesn't churn when role gating
// lands), but no handler enforces them today. If you need
// least-privilege gating before that lands, do it at the IdP /
// allowlist layer (auth.oidc.allowed_groups) - not by
// hand-rolling an admin check in a single handler, which creates
// a misleading "this is gated" signal across the rest.
func requireAuth(rt *env.Runtime) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if rt.Config.Auth.Disabled {
			return c.Next()
		}

		raw := authdomain.SessionToken(c)
		if raw == "" {
			return response.Unauthorized(c, "authentication required")
		}

		claims, err := authenticator.ParseToken(rt.Config.Auth.JWTSecret, raw)
		if err != nil {
			// Keep the reason server-side. Distinguishing "expired"
			// from "bad signature" only helps a token forger.
			slog.Debug("auth: session token rejected", "err", err, "client_ip", c.IP())

			return response.Unauthorized(c, "invalid session")
		}

		u, err := rt.Store.User.GetByID(c.UserContext(), claims.UserID)
		if err != nil {
			return response.Internal(c, err)
		}

		if u == nil || u.Disabled {
			return response.Unauthorized(c, "user not found or disabled")
		}

		if claims.RefreshVersion != u.RefreshVersion {
			return response.Unauthorized(c, "session revoked")
		}

		// Turning a sign-in method off ends the sessions it issued.
		if !methodEnabled(rt, claims.Method) {
			return response.Unauthorized(c, "session revoked")
		}

		// The allowlist can change while a session is live. Groups are
		// only known at sign-in, so they are not checked here.
		if rt.OIDC != nil {
			if err := rt.OIDC.AdmitEmail(claims.Email); err != nil {
				slog.Warn("auth: session no longer on the allowlist", "user_id", u.ID, "err", err, "client_ip", c.IP())

				return response.Unauthorized(c, "session revoked")
			}
		}

		c.Locals(authdomain.UserLocalKey, u)

		return c.Next()
	}
}

func methodEnabled(rt *env.Runtime, method string) bool {
	switch method {
	case authenticator.MethodLocal:
		return rt.Config.Auth.Local.Enabled
	case authenticator.MethodOIDC:
		return rt.OIDC != nil
	default:
		return false
	}
}

// rejectEncodedBody answers 415 to any compressed request body.
// Fiber's c.Body() inflates by Content-Encoding with no output limit,
// so bodyLimit alone does not bound memory. Every header line is
// checked because Fiber honors the last one, not the first.
func rejectEncodedBody(c *fiber.Ctx) error {
	for _, v := range c.Request().Header.PeekAll(fiber.HeaderContentEncoding) {
		enc := strings.TrimSpace(string(v))
		if enc != "" && !strings.EqualFold(enc, "identity") {
			return response.UnsupportedMediaType(c, "compressed request bodies are not supported")
		}
	}

	return c.Next()
}
