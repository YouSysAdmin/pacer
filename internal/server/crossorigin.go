// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"log/slog"
	"net/http"
	"net/url"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/response"
)

// rejectCrossOrigin refuses state-changing requests that a browser
// sent from a page of another origin. SameSite=Strict lets a sibling
// subdomain through and means nothing when auth is disabled.
//
// Callers that are not browsers (GitHub, runners, curl) send neither
// Origin nor Sec-Fetch-Site and pass.
//
// The origin of publicURL is always accepted, for proxies that rewrite
// the Host header.
func rejectCrossOrigin(publicURL string) fiber.Handler {
	guard := http.NewCrossOriginProtection()
	if u, err := url.Parse(publicURL); err == nil && u.Host != "" {
		if err := guard.AddTrustedOrigin(u.Scheme + "://" + u.Host); err != nil {
			slog.Warn("server: public_url not usable as a trusted origin", "err", err)
		}
	}

	return func(c *fiber.Ctx) error {
		req := &http.Request{
			Method: c.Method(),
			Host:   string(c.Request().Host()),
			Header: http.Header{},
			URL:    &url.URL{Path: c.Path()},
		}
		for _, h := range []string{"Origin", "Sec-Fetch-Site"} {
			if v := c.Get(h); v != "" {
				req.Header.Set(h, v)
			}
		}

		if err := guard.Check(req); err != nil {
			slog.Warn("server: cross-origin request rejected",
				"method", c.Method(), "path", c.Path(), "origin", c.Get("Origin"), "client_ip", c.IP())

			return response.Forbidden(c, "cross-origin request rejected, open the console at server.public_url")
		}

		return c.Next()
	}
}
