package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestGetRemoteAddr(t *testing.T) {
	config := &Config{trustedProxies: parseTrustedProxies("192.0.2.1, 203.0.113.0/24, 2001:db8:1::/48, nonsense")}

	tests := []struct {
		name, remote, want string
		forwarded          []string
	}{
		{"direct", "198.51.100.7:1000", "198.51.100.7", nil},
		{"direct, header ignored", "198.51.100.7:1000", "198.51.100.7", []string{"10.0.0.1"}},
		{"direct ipv6", "[2001:db8::7]:1000", "2001:db8::7", nil},
		{"mapped ipv4 proxy", "[::ffff:192.0.2.1]:1000", "198.51.100.7", []string{"198.51.100.7"}},
		{"proxy without header", "192.0.2.1:1000", "192.0.2.1", nil},
		{"last entry wins", "192.0.2.1:1000", "198.51.100.7", []string{"10.0.0.1, 198.51.100.7"}},
		{"several headers", "192.0.2.1:1000", "198.51.100.7", []string{"10.0.0.1", "198.51.100.7"}},
		{"second trusted proxy skipped", "192.0.2.1:1000", "198.51.100.7", []string{"10.0.0.1, 198.51.100.7, 203.0.113.9"}},
		{"ipv6 client", "192.0.2.1:1000", "2001:db8::7", []string{"2001:db8::7"}},
		{"entry with port", "192.0.2.1:1000", "198.51.100.7", []string{"198.51.100.7:5000"}},
		{"unreadable entry", "192.0.2.1:1000", "192.0.2.1", []string{"198.51.100.7, unknown"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = test.remote
			for _, f := range test.forwarded {
				r.Header.Add("X-Forwarded-For", f)
			}
			if got := config.GetRemoteAddr(r); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestLoginLimitBehindProxy(t *testing.T) {
	controller := newTestController(t)
	controller.Database.Config.trustedProxies = parseTrustedProxies("192.0.2.1")

	for i := 0; i < 3; i++ {
		login(controller, "wrong", "192.0.2.1:1000", "198.51.100.7")
	}
	if w := login(controller, testPassword, "192.0.2.1:1000", "203.0.113.1, 198.51.100.7"); w.Code != http.StatusUnauthorized {
		t.Fatalf("same client: got status %d, want 401", w.Code)
	}
	if w := login(controller, testPassword, "192.0.2.1:1000", "198.51.100.8"); w.Code != http.StatusOK {
		t.Fatalf("other client: got status %d, want 200", w.Code)
	}
}

func TestExpiredAttemptsAreRemoved(t *testing.T) {
	controller := newTestController(t)
	admin := controller.Admin

	login(controller, "wrong", "192.0.2.1:1000", "")
	admin.Attempts["192.0.2.1"].Date = time.Now().Add(-admin.AttemptsMaxDelay)
	login(controller, "wrong", "192.0.2.2:1000", "")

	if _, ok := admin.Attempts["192.0.2.1"]; ok || len(admin.Attempts) != 1 {
		t.Fatalf("got %d stored addresses, want 1", len(admin.Attempts))
	}
}

func TestOldestTokenIsDropped(t *testing.T) {
	controller := newTestController(t)

	first := loginToken(t, controller)
	conn := dial(t, newAdminServer(t, controller))
	conn.WriteMessage(websocket.TextMessage, []byte(first))
	if !receives(controller, conn) {
		t.Fatal("a connection with a valid token received nothing")
	}

	for i := 0; i < adminMaxTokens; i++ {
		loginToken(t, controller)
	}

	if controller.Admin.ValidateToken(first) {
		t.Fatal("the oldest token is still valid")
	}
	if n := len(controller.Admin.Tokens); n != adminMaxTokens {
		t.Fatalf("got %d tokens, want %d", n, adminMaxTokens)
	}

	controller.Admin.mutex.Lock()
	defer controller.Admin.mutex.Unlock()
	if n := len(controller.Admin.Conns); n != 0 {
		t.Fatalf("got %d connections, want 0", n)
	}
}
