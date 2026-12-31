// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"net/netip"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v2"
)

// resolveClientIP reduces X-Forwarded-For to the one address the
// trusted proxies vouch for, so c.IP() and the access log agree on it.
// From any other peer the header is dropped.
//
// A proxy appends the address it saw, so everything left of the last
// untrusted entry is whatever the client chose to send.
func resolveClientIP(trusted []string) fiber.Handler {
	proxies := parsePrefixes(trusted)

	return func(c *fiber.Ctx) error {
		var hops []string
		for _, line := range c.Request().Header.PeekAll(fiber.HeaderXForwardedFor) {
			hops = append(hops, strings.Split(string(line), ",")...)
		}

		c.Request().Header.Del(fiber.HeaderXForwardedFor)
		if len(proxies) > 0 && c.IsProxyTrusted() {
			peer := c.Context().RemoteIP().String()
			c.Request().Header.Set(fiber.HeaderXForwardedFor, clientFromHops(hops, peer, proxies))
		}

		return c.Next()
	}
}

// clientFromHops walks hops from the right and returns the first
// address that is not a trusted proxy. When the walk ends early, on
// garbage or on a chain of proxies only, the last address read counts.
func clientFromHops(hops []string, peer string, proxies []netip.Prefix) string {
	client := peer
	for _, hop := range slices.Backward(hops) {
		addr, ok := parseHop(hop)
		if !ok {
			break
		}

		client = addr.String()
		if !slices.ContainsFunc(proxies, func(p netip.Prefix) bool { return p.Contains(addr) }) {
			break
		}
	}

	return client
}

// parseHop reads one entry. Some proxies append the client port.
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	addr, err := netip.ParseAddr(s)
	if err != nil {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}, false
		}

		addr = ap.Addr()
	}

	return addr.Unmap().WithZone(""), true
}

// parsePrefixes accepts addresses and CIDRs. Fiber already warns about
// entries that are neither, so they are skipped here.
func parsePrefixes(entries []string) []netip.Prefix {
	var out []netip.Prefix
	for _, e := range entries {
		if p, err := netip.ParsePrefix(e); err == nil {
			out = append(out, p)
		} else if a, err := netip.ParseAddr(e); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}

	return out
}

// clientKey is the rate limit key of a request.
func clientKey(c *fiber.Ctx) string {
	addr, ok := parseHop(c.IP())
	if !ok {
		return c.IP()
	}

	return clientNetwork(addr).String()
}
