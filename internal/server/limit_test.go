// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/yousysadmin/pacer/internal/core/tlsutils"
)

// serveOn starts srv on a loopback port and returns its address.
func serveOn(t *testing.T, srv *Server, limit, perClient int) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- srv.serve(ln, limit, perClient) }()
	t.Cleanup(func() {
		_ = srv.app.ShutdownWithTimeout(time.Second)
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})

	return ln.Addr().String()
}

func healthz(addr string, secure bool) error {
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
	}}
	scheme := "http"
	if secure {
		scheme = "https"
	}

	resp, err := c.Get(scheme + "://" + addr + "/healthz")
	if err != nil {
		return err
	}

	return resp.Body.Close()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 50 {
		if ok() {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal(what)
}

// Silent clients above the limit used to stop the accept loop for good.
func TestServe_SilentClientsDoNotStopTheServer(t *testing.T) {
	for name, secure := range map[string]bool{"plain": false, "tls": true} {
		t.Run(name, func(t *testing.T) {
			srv, _ := sessionServer(t, nil)
			if secure {
				cfg, err := tlsutils.Build(tlsutils.Config{Mode: "self", FQDN: "localhost"})
				if err != nil {
					t.Fatal(err)
				}

				srv.tlsCfg = cfg
			}

			addr := serveOn(t, srv, 3, 100)
			if err := healthz(addr, secure); err != nil {
				t.Fatalf("before: %v", err)
			}

			var silent []net.Conn
			for range 6 {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}

				defer func() { _ = c.Close() }()
				silent = append(silent, c)
			}

			// The last one was refused, not left waiting.
			_ = silent[5].SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := silent[5].Read(make([]byte, 1)); err == nil || isTimeout(err) {
				t.Fatalf("connection above the limit: %v", err)
			}

			for _, c := range silent[:3] {
				_ = c.Close()
			}

			eventually(t, "the server did not recover", func() bool { return healthz(addr, secure) == nil })
		})
	}
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)

	return ok && ne.Timeout()
}

func TestLimitListener_PerClient(t *testing.T) {
	for name, tc := range map[string]struct {
		trusted []string
		refused bool
	}{
		"client": {nil, true},
		"proxy":  {[]string{"127.0.0.0/8"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			inner, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}

			ln := newLimitListener(inner, 10, 1, tc.trusted)
			defer func() { _ = ln.Close() }()
			accepted := make(chan net.Conn, 10)
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}

					accepted <- c
				}
			}()

			dial := func() net.Conn {
				c, err := net.Dial("tcp", inner.Addr().String())
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = c.Close() })

				return c
			}
			dial()
			first := <-accepted
			second := dial()
			_ = second.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if _, err := second.Read(make([]byte, 1)); errors.Is(err, io.EOF) != tc.refused {
				t.Fatalf("second connection: %v", err)
			}

			// Closing twice must free one slot only.
			_ = first.Close()
			_ = first.Close()
			dial()
			select {
			case c := <-accepted:
				_ = c.Close()
			case <-time.After(2 * time.Second):
				t.Fatal("the slot was not freed")
			}
		})
	}
}

func TestClientNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7":            "192.0.2.7/32",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::/64",
	} {
		if got := clientNetwork(netip.MustParseAddr(in)).String(); got != want {
			t.Errorf("%s: want %s, got %s", in, want, got)
		}
	}
}

func TestClientKey_GroupsIPv6(t *testing.T) {
	app := fiber.New(fiber.Config{ProxyHeader: fiber.HeaderXForwardedFor})
	app.Get("/", func(c *fiber.Ctx) error { return c.SendString(clientKey(c)) })
	for in, want := range map[string]string{
		"2001:db8::1": "2001:db8::/64",
		"192.0.2.7":   "192.0.2.7/32",
		"garbage":     "garbage",
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set(fiber.HeaderXForwardedFor, in)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}

		if b, _ := io.ReadAll(resp.Body); string(b) != want {
			t.Errorf("%s: want %s, got %s", in, want, b)
		}
	}
}
