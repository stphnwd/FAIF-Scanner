package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/gorilla/websocket"
)

// openAdminSocket returns a connection that receives configurations.
func openAdminSocket(t *testing.T, controller *Controller, server *httptest.Server, token string) *websocket.Conn {
	t.Helper()

	conn := dial(t, server)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(token)); err != nil {
		t.Fatal(err)
	}
	if !receives(controller, conn) {
		t.Fatal("a connection with a valid token received nothing")
	}
	return conn
}

// wantClosed fails unless the server closes conn with the code that makes the
// admin page return to its login form.
func wantClosed(t *testing.T, conn *websocket.Conn, within time.Duration) {
	t.Helper()

	conn.SetReadDeadline(time.Now().Add(within))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("want close code 1000, got %v", err)
			}
			return
		}
	}
}

func changePassword(controller *Controller, token string, body map[string]string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/api/admin/password", bytes.NewReader(b))
	r.Header.Set("Authorization", token)
	w := httptest.NewRecorder()
	controller.Admin.PasswordHandler(w, r)
	return w
}

func TestSessionLifetime(t *testing.T) {
	controller := newTestController(t)

	before := time.Now()
	token := loginToken(t, controller)

	claims := jwt.RegisteredClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.ExpiresAt == nil {
		t.Fatal("the token has no expiry")
	}
	if d := claims.ExpiresAt.Sub(before); d < 12*time.Hour-time.Minute || d > 12*time.Hour+time.Minute {
		t.Fatalf("the token expires after %v, want 12h", d)
	}
}

func TestExpiredSessionEnds(t *testing.T) {
	controller := newTestController(t)
	controller.Admin.SessionLifetime = 3 * time.Second

	token := loginToken(t, controller)
	conn := openAdminSocket(t, controller, newAdminServer(t, controller), token)

	if !controller.Admin.ValidateToken(token) {
		t.Fatal("a new session is not valid")
	}

	wantClosed(t, conn, 6*time.Second)

	if controller.Admin.ValidateToken(token) {
		t.Fatal("an expired session is still valid")
	}

	controller.Admin.mutex.Lock()
	defer controller.Admin.mutex.Unlock()
	if n := len(controller.Admin.Tokens); n != 0 {
		t.Fatalf("got %d stored tokens, want 0", n)
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	controller := newTestController(t)
	server := newAdminServer(t, controller)

	own := loginToken(t, controller)
	other := loginToken(t, controller)
	ownConn := openAdminSocket(t, controller, server, own)
	otherConn := openAdminSocket(t, controller, server, other)

	w := changePassword(controller, own, map[string]string{"currentPassword": testPassword, "newPassword": "new-password"})
	if w.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", w.Code)
	}

	if controller.Admin.ValidateToken(other) {
		t.Fatal("another session is still valid")
	}
	wantClosed(t, otherConn, 2*time.Second)

	if !controller.Admin.ValidateToken(own) {
		t.Fatal("the session that changed the password has ended")
	}
	if !receives(controller, ownConn) {
		t.Fatal("the connection of the session that changed the password was closed")
	}

	if w := login(controller, "new-password", "192.0.2.20:1000", ""); w.Code != http.StatusOK {
		t.Fatalf("login with the new password: got status %d, want 200", w.Code)
	}
}

func TestRefusedPasswordChangeKeepsSessions(t *testing.T) {
	controller := newTestController(t)

	own := loginToken(t, controller)
	other := loginToken(t, controller)

	w := changePassword(controller, own, map[string]string{"currentPassword": "wrong", "newPassword": "new-password"})
	if w.Code != http.StatusExpectationFailed {
		t.Fatalf("got status %d, want 417", w.Code)
	}
	if !controller.Admin.ValidateToken(own) || !controller.Admin.ValidateToken(other) {
		t.Fatal("a refused change ended a session")
	}
}

func TestPasswordChangeRefusesEarlierLogin(t *testing.T) {
	controller := newTestController(t)
	admin := controller.Admin

	own := loginToken(t, controller)

	// A login that has read the counter but has not stored its token yet.
	started := admin.passwordChanges

	if w := changePassword(controller, own, map[string]string{"newPassword": "new-password"}); w.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", w.Code)
	}
	if admin.addToken("late", started) {
		t.Fatal("a login that began before the change got a session")
	}
	if n := len(admin.Tokens); n != 1 {
		t.Fatalf("got %d stored tokens, want 1", n)
	}
}
