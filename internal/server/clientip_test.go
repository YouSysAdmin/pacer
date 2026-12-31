// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// testPeer is the peer address of every app.Test request.
const testPeer = "0.0.0.0"

func newTestServer(t *testing.T, cfg env.Config) (*Server, *bytes.Buffer) {
	t.Helper()
	cfg.GitHub.Disabled = true
	cfg.AWS.Disabled = true
	rt := runtimeutil.NewRuntime(t, &cfg)
	logs := &bytes.Buffer{}
	rt.Log = slog.New(slog.NewJSONHandler(logs, nil))
	srv, err := New(Options{Runtime: rt})
	if err != nil {
		t.Fatal(err)
	}

	return srv, logs
}

func TestResolveClientIP(t *testing.T) {
	lb := []string{testPeer, "10.0.0.0/8", "::1"}
	for name, tc := range map[string]struct {
		trusted []string
		xff     []string
		want    string
	}{
		"one hop":              {lb, []string{"203.0.113.7"}, "203.0.113.7"},
		"client sent its own":  {lb, []string{"1.1.1.1, 203.0.113.7"}, "203.0.113.7"},
		"proxies in between":   {lb, []string{"1.1.1.1, 203.0.113.7, 10.0.0.5,::1"}, "203.0.113.7"},
		"two header lines":     {lb, []string{"1.1.1.1", "203.0.113.7"}, "203.0.113.7"},
		"with port":            {lb, []string{"203.0.113.7:4711"}, "203.0.113.7"},
		"ipv6":                 {lb, []string{"1.1.1.1, 2001:db8::7"}, "2001:db8::7"},
		"ipv6 with port":       {lb, []string{"[2001:db8::7]:4711"}, "2001:db8::7"},
		"mapped ipv4":          {lb, []string{"203.0.113.7, ::ffff:10.0.0.5"}, "203.0.113.7"},
		"garbage behind proxy": {lb, []string{"1.1.1.1, <x>, 10.0.0.5"}, "10.0.0.5"},
		"only garbage":         {lb, []string{"<x>"}, testPeer},
		"only proxies":         {lb, []string{"10.0.0.4, 10.0.0.5"}, "10.0.0.4"},
		"no header":            {lb, nil, testPeer},
		"untrusted peer":       {[]string{"10.0.0.0/8"}, []string{"1.1.1.1"}, testPeer},
		"no proxies":           {nil, []string{"1.1.1.1"}, testPeer},
		"bad config entry":     {[]string{"lb.internal"}, []string{"1.1.1.1"}, testPeer},
	} {
		t.Run(name, func(t *testing.T) {
			srv, logs := newTestServer(t, env.Config{
				Server: env.ServerConfig{TrustedProxies: tc.trusted},
				Auth:   env.AuthConfig{Disabled: true},
			})

			// Same app config, with a route that shows c.IP().
			app := fiber.New(srv.app.Config())
			app.Use(resolveClientIP(tc.trusted))
			app.Get("/ip", func(c *fiber.Ctx) error { return c.SendString(c.IP()) })

			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}

			resp, err := app.Test(req, -1)
			if err != nil {
				t.Fatal(err)
			}

			if got, _ := io.ReadAll(resp.Body); string(got) != tc.want {
				t.Errorf("c.IP(): want %s, got %s", tc.want, got)
			}

			// The real server, seen through its access log.
			req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}

			if _, err := srv.app.Test(req, -1); err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(logs.String(), `"ip":"`+tc.want+`"`) {
				t.Errorf("access log lacks %s: %s", tc.want, logs)
			}
		})
	}
}

func TestLoginLimit_NotResetByForwardedFor(t *testing.T) {
	srv, _ := newTestServer(t, env.Config{
		Server: env.ServerConfig{TrustedProxies: []string{testPeer}},
		Auth:   env.AuthConfig{JWTSecret: sessionSecret, Local: env.AuthLocalConfig{Enabled: true}},
	})
	login := func(xff string) int {
		return srv.send(t, http.MethodPost, "/api/auth/login", map[string]string{"X-Forwarded-For": xff})
	}
	for n := range 10 {
		if got := login("1.1.1." + strconv.Itoa(n) + ", 203.0.113.7"); got == http.StatusTooManyRequests {
			t.Fatalf("attempt %d limited too early", n)
		}
	}

	if got := login("9.9.9.9, 203.0.113.7"); got != http.StatusTooManyRequests {
		t.Errorf("a new spoofed address must not reset the limit, got %d", got)
	}

	if got := login("203.0.113.8"); got == http.StatusTooManyRequests {
		t.Error("another client must have its own limit")
	}
}
