// Copyright (C) 2019-2026 Chrystian Huot <chrystian.huot@saubeo.solutions>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>
//
// WebSocket API Access Policy:
// This WebSocket API is reserved exclusively for Saubeo Solutions and its native applications.
// Unauthorized access is strictly prohibited.
// See API_ACCESS_POLICY.md for full terms.

package main

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// parseTrustedProxies reads a comma separated list of addresses and networks.
// An entry that cannot be read is reported and left out, so it is not trusted.
func parseTrustedProxies(s string) []netip.Prefix {
	prefixes := []netip.Prefix{}

	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); len(f) == 0 {
			continue
		}

		if prefix, err := netip.ParsePrefix(f); err == nil {
			prefixes = append(prefixes, prefix.Masked())
		} else if addr, err := netip.ParseAddr(f); err == nil {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		} else {
			log.Printf("trusted_proxies: ignoring invalid entry %q", f)
		}
	}

	return prefixes
}

func parseAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)

	if addrPort, err := netip.ParseAddrPort(s); err == nil {
		return addrPort.Addr().Unmap().WithZone(""), true
	}

	if addr, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return addr.Unmap().WithZone(""), true
	}

	return netip.Addr{}, false
}

func (config *Config) isTrustedProxy(addr netip.Addr) bool {
	for _, prefix := range config.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}

	return false
}

// GetRemoteAddr returns the address of the client. X-Forwarded-For is used only
// when the connection comes from a trusted proxy. Each proxy adds its entry at
// the end, so the list is read from the end up to the first entry that is not a
// trusted proxy itself; anything before that was supplied by the client.
func (config *Config) GetRemoteAddr(r *http.Request) string {
	addr, ok := parseAddr(r.RemoteAddr)
	if !ok {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			return host
		}
		return r.RemoteAddr
	}

	entries := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")

	for i := len(entries) - 1; i >= 0 && config.isTrustedProxy(addr); i-- {
		next, ok := parseAddr(entries[i])
		if !ok {
			break
		}
		addr = next
	}

	return addr.String()
}
