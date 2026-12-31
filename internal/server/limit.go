// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// limitListener closes connections above a total and a per-address
// limit. It sits below TLS, where a refusal costs no handshake.
// fasthttp has a limit of its own, but answers above it from the accept
// loop, which a silent TLS client can block.
type limitListener struct {
	net.Listener

	max, maxPerClient int

	// trusted proxies carry many clients, so only max applies to them.
	trusted []netip.Prefix

	mu        sync.Mutex
	open      int
	perClient map[netip.Prefix]int
	lastWarn  time.Time
}

func newLimitListener(ln net.Listener, limit, perClient int, trusted []string) *limitListener {
	return &limitListener{
		Listener:     ln,
		max:          limit,
		maxPerClient: perClient,
		trusted:      parsePrefixes(trusted),
		perClient:    map[netip.Prefix]int{},
	}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}

		client := l.clientOf(c.RemoteAddr())
		if l.acquire(client) {
			return &limitedConn{Conn: c, release: sync.OnceFunc(func() { l.release(client) })}, nil
		}

		_ = c.Close()
	}
}

// clientOf returns the network a connection counts against. The zero
// value means only the total applies.
func (l *limitListener) clientOf(a net.Addr) netip.Prefix {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Prefix{}
	}

	addr := ap.Addr().Unmap().WithZone("")
	if slices.ContainsFunc(l.trusted, func(p netip.Prefix) bool { return p.Contains(addr) }) {
		return netip.Prefix{}
	}

	return clientNetwork(addr)
}

func (l *limitListener) acquire(client netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open >= l.max || (client.IsValid() && l.perClient[client] >= l.maxPerClient) {
		if time.Since(l.lastWarn) > time.Minute {
			l.lastWarn = time.Now()
			slog.Warn("connection limit reached, refusing connections", "client", client.String(), "open", l.open)
		}

		return false
	}

	l.open++
	if client.IsValid() {
		l.perClient[client]++
	}

	return true
}

func (l *limitListener) release(client netip.Prefix) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
	if !client.IsValid() {
		return
	}

	l.perClient[client]--
	if l.perClient[client] <= 0 {
		delete(l.perClient, client)
	}
}

type limitedConn struct {
	net.Conn

	release func()
}

func (c *limitedConn) Close() error {
	defer c.release()

	return c.Conn.Close()
}

// clientNetwork is the address itself for IPv4 and its /64 for IPv6,
// the smallest block one client usually holds.
func clientNetwork(addr netip.Addr) netip.Prefix {
	bits := addr.BitLen()
	if addr.Is6() {
		bits = 64
	}

	return netip.PrefixFrom(addr, bits).Masked()
}
