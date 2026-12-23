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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

const (
	adminAuthTimeout  = 10 * time.Second
	adminWriteTimeout = 10 * time.Second
	adminMaxTokens    = 5

	// adminSessionLifetime is counted from the login and is not extended by use.
	adminSessionLifetime = 12 * time.Hour
)

type Admin struct {
	Attempts         AdminLoginAttempts
	AttemptsMax      uint
	AttemptsMaxDelay time.Duration
	Conns            map[*AdminConn]bool
	Controller       *Controller
	SessionLifetime  time.Duration
	Tokens           []string

	// mutex protects Attempts, Conns, Tokens, passwordChanges and running. It is
	// never held while the network or the database is used.
	mutex   sync.Mutex
	running bool

	// passwordChanges counts the password changes. A login that began before a
	// change is refused after it.
	passwordChanges uint

	// configMutex serializes changes to the configuration and the reading of it.
	configMutex sync.Mutex
}

// AdminConn is an admin page that has sent a valid token.
type AdminConn struct {
	conn  *websocket.Conn
	token string
	mutex sync.Mutex
}

func (c *AdminConn) write(b []byte) error {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.conn.SetWriteDeadline(time.Now().Add(adminWriteTimeout))

	return c.conn.WriteMessage(websocket.TextMessage, b)
}

// closeAdminSocket sends the close code that makes the admin page return to its
// login form instead of connecting again.
func closeAdminSocket(conn *websocket.Conn) {
	conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	conn.Close()
}

type AdminLoginAttempt struct {
	Count uint
	Date  time.Time
}

type AdminLoginAttempts map[string]*AdminLoginAttempt

func NewAdmin(controller *Controller) *Admin {
	return &Admin{
		Attempts:         AdminLoginAttempts{},
		AttemptsMax:      uint(3),
		AttemptsMaxDelay: 10 * time.Minute,
		Conns:            map[*AdminConn]bool{},
		Controller:       controller,
		SessionLifetime:  adminSessionLifetime,
		Tokens:           []string{},
	}
}

func (admin *Admin) BroadcastConfig() {
	admin.configMutex.Lock()
	b, err := json.Marshal(admin.GetConfig())
	admin.configMutex.Unlock()

	if err != nil {
		return
	}

	admin.mutex.Lock()
	conns := make([]*AdminConn, 0, len(admin.Conns))
	for conn := range admin.Conns {
		conns = append(conns, conn)
	}
	admin.mutex.Unlock()

	for _, conn := range conns {
		if err := conn.write(b); err != nil {
			admin.unregister(conn)
		}
	}
}

// ChangePassword sets a new admin password and ends every session except the
// one of token.
func (admin *Admin) ChangePassword(currentPassword any, newPassword string, token string) error {
	var (
		err  error
		hash []byte
	)

	if len(newPassword) == 0 {
		return errors.New("newPassword is empty")
	}

	switch v := currentPassword.(type) {
	case string:
		if err = bcrypt.CompareHashAndPassword([]byte(admin.Controller.Options.adminPassword), []byte(v)); err != nil {
			return err
		}
	}

	if hash, err = bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost); err != nil {
		return err
	}

	// Also when saving fails, because the new password is in use from here on.
	defer admin.endOtherSessions(token)

	admin.Controller.Options.adminPassword = string(hash)
	admin.Controller.Options.adminPasswordNeedChange = newPassword == defaults.adminPassword

	if err := admin.Controller.Options.Write(admin.Controller.Database); err != nil {
		return err
	}

	if err := admin.Controller.Options.Read(admin.Controller.Database); err != nil {
		return err
	}

	admin.Controller.Logs.LogEvent(LogLevelWarn, "admin password changed.")

	return nil
}

func (admin *Admin) ConfigHandler(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Header.Get("upgrade"), "websocket") {
		upgrader := websocket.Upgrader{}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		go admin.serveSocket(conn)

	} else {
		logError := func(err error) {
			admin.Controller.Logs.LogEvent(LogLevelError, fmt.Sprintf("admin.confighandler.put: %s", err.Error()))
		}

		t := admin.GetAuthorization(r)
		if !admin.ValidateToken(t) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		switch r.Method {
		case http.MethodGet:
			admin.configMutex.Lock()
			defer admin.configMutex.Unlock()

			admin.SendConfig(w)

		case http.MethodPut:
			m := map[string]any{}
			err := decodeBody(w, r, maxAdminBodySize, &m)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			admin.configMutex.Lock()
			defer admin.configMutex.Unlock()

			admin.Controller.Dirwatches.Stop()

			switch v := m["access"].(type) {
			case []any:
				admin.Controller.Accesses.FromMap(v)
				err := admin.Controller.Accesses.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Accesses.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["apiKeys"].(type) {
			case []any:
				admin.Controller.Apikeys.FromMap(v)
				err = admin.Controller.Apikeys.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Apikeys.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["dirWatch"].(type) {
			case []any:
				admin.Controller.Dirwatches.FromMap(v)
				err = admin.Controller.Dirwatches.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Dirwatches.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["downstreams"].(type) {
			case []any:
				admin.Controller.Downstreams.FromMap(v)
				err = admin.Controller.Downstreams.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Downstreams.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["groups"].(type) {
			case []any:
				admin.Controller.Groups.FromMap(v)
				err = admin.Controller.Groups.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Groups.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["options"].(type) {
			case map[string]any:
				admin.Controller.Options.FromMap(v)
				err = admin.Controller.Options.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				}
			}

			switch v := m["systems"].(type) {
			case []any:
				admin.Controller.Systems.FromMap(v)
				err = admin.Controller.Systems.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Systems.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			switch v := m["tags"].(type) {
			case []any:
				admin.Controller.Tags.FromMap(v)
				err = admin.Controller.Tags.Write(admin.Controller.Database)
				if err != nil {
					logError(err)
				} else {
					err = admin.Controller.Tags.Read(admin.Controller.Database)
					if err != nil {
						logError(err)
					}
				}
			}

			admin.Controller.EmitConfig()
			admin.Controller.Dirwatches.Start(admin.Controller)

			admin.SendConfig(w)

			admin.Controller.Logs.LogEvent(LogLevelWarn, "configuration changed")

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func (admin *Admin) GetAuthorization(r *http.Request) string {
	return r.Header.Get("Authorization")
}

func (admin *Admin) GetConfig() map[string]any {
	systems := []map[string]any{}
	for _, system := range admin.Controller.Systems.List {
		systems = append(systems, map[string]any{
			"_id":          system.RowId,
			"autoPopulate": system.AutoPopulate,
			"blacklists":   system.Blacklists,
			"id":           system.Id,
			"label":        system.Label,
			"led":          system.Led,
			"order":        system.Order,
			"talkgroups":   system.Talkgroups.List,
			"units":        system.Units.List,
		})
	}

	return map[string]any{
		"access":      admin.Controller.Accesses.List,
		"apiKeys":     admin.Controller.Apikeys.List,
		"dirWatch":    admin.Controller.Dirwatches.List,
		"downstreams": admin.Controller.Downstreams.List,
		"groups":      admin.Controller.Groups.List,
		"options":     admin.Controller.Options,
		"systems":     systems,
		"tags":        admin.Controller.Tags.List,
	}
}

func (admin *Admin) LogsHandler(w http.ResponseWriter, r *http.Request) {
	t := admin.GetAuthorization(r)
	if !admin.ValidateToken(t) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodPost:
		m := map[string]any{}
		err := decodeBody(w, r, maxAdminBodySize, &m)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		logOptions := NewLogSearchOptions().FromMap(m)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		r, err := admin.Controller.Logs.Search(logOptions, admin.Controller.Database)
		if err != nil {
			admin.Controller.Logs.LogEvent(LogLevelError, err.Error())
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		b, err := json.Marshal(r)
		if err != nil {
			admin.Controller.Logs.LogEvent(LogLevelError, err.Error())
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		w.Write(b)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) LoginHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		m := map[string]any{}

		if err := decodeBody(w, r, maxLoginBodySize, &m); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		remoteAddr := admin.Controller.Config.GetRemoteAddr(r)

		if allowed, first := admin.countAttempt(remoteAddr); !allowed {
			if first {
				admin.Controller.Logs.LogEvent(LogLevelWarn, fmt.Sprintf("too many login attempts for ip=\"%v\"", remoteAddr))
			}

			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		admin.mutex.Lock()
		passwordChanges := admin.passwordChanges
		admin.mutex.Unlock()

		ok := false

		switch v := m["password"].(type) {
		case string:
			if len(v) > 0 {
				if err := bcrypt.CompareHashAndPassword([]byte(admin.Controller.Options.adminPassword), []byte(v)); err == nil {
					ok = true
				}
			}
		}

		if !ok {
			admin.Controller.Logs.LogEvent(LogLevelWarn, fmt.Sprintf("invalid login attempt for ip %v", remoteAddr))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		id, err := uuid.NewRandom()

		if err != nil {
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(admin.SessionLifetime)),
			ID:        id.String(),
		})
		sToken, err := token.SignedString([]byte(admin.Controller.Options.secret))

		if err != nil {
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		if !admin.addToken(sToken, passwordChanges) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		admin.clearAttempts(remoteAddr)

		b, err := json.Marshal(map[string]any{
			"passwordNeedChange": true,
			"token":              sToken,
		})
		if err != nil {
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		w.Write(b)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) LogoutHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		t := admin.GetAuthorization(r)
		if !admin.ValidateToken(t) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		admin.removeToken(t)
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) PasswordHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var (
			b               []byte
			currentPassword any
			newPassword     string
		)

		logError := func(err error) {
			admin.Controller.Logs.LogEvent(LogLevelError, fmt.Sprintf("admin.passwordhandler.post: %s", err.Error()))
		}

		t := admin.GetAuthorization(r)
		if !admin.ValidateToken(t) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		m := map[string]any{}
		err := decodeBody(w, r, maxAdminBodySize, &m)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		switch v := m["currentPassword"].(type) {
		case string:
			currentPassword = v
		}

		switch v := m["newPassword"].(type) {
		case string:
			newPassword = v
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if err = admin.ChangePassword(currentPassword, newPassword, t); err != nil {
			logError(errors.New("unable to change admin password, current password is invalid"))
			w.WriteHeader(http.StatusExpectationFailed)
			return
		}

		if b, err = json.Marshal(map[string]any{"passwordNeedChange": admin.Controller.Options.adminPasswordNeedChange}); err == nil {
			w.Write(b)
		} else {
			w.WriteHeader(http.StatusExpectationFailed)
		}

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) SendConfig(w http.ResponseWriter) {
	var m map[string]any
	_, docker := os.LookupEnv("DOCKER")
	if docker {
		m = map[string]any{
			"config":             admin.GetConfig(),
			"docker":             docker,
			"passwordNeedChange": admin.Controller.Options.adminPasswordNeedChange,
		}
	} else {
		m = map[string]any{
			"config":             admin.GetConfig(),
			"passwordNeedChange": admin.Controller.Options.adminPasswordNeedChange,
		}
	}
	if b, err := json.Marshal(m); err == nil {
		w.Write(b)
	} else {
		w.WriteHeader(http.StatusExpectationFailed)
	}
}

func (admin *Admin) Start() error {
	admin.mutex.Lock()
	defer admin.mutex.Unlock()

	if admin.running {
		return errors.New("admin already running")
	}

	admin.running = true

	return nil
}

func (admin *Admin) UserAddHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		logError := func(err error) {
			admin.Controller.Logs.LogEvent(LogLevelError, fmt.Sprintf("admin.useraddhandler.post: %s", err.Error()))
		}

		t := admin.GetAuthorization(r)
		if !admin.ValidateToken(t) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		m := map[string]any{}
		err := decodeBody(w, r, maxAdminBodySize, &m)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		admin.Controller.Accesses.Add(NewAccess().FromMap(m))

		if err := admin.Controller.Accesses.Write(admin.Controller.Database); err == nil {
			if err := admin.Controller.Accesses.Read(admin.Controller.Database); err == nil {
				admin.BroadcastConfig()
				w.WriteHeader(http.StatusOK)
			} else {
				logError(err)
				w.WriteHeader(http.StatusExpectationFailed)
			}
		} else {
			logError(err)
			w.WriteHeader(http.StatusExpectationFailed)
		}

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) UserRemoveHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		logError := func(err error) {
			admin.Controller.Logs.LogEvent(LogLevelError, fmt.Sprintf("admin.userremovehandler.post: %s", err.Error()))
		}

		t := admin.GetAuthorization(r)
		if !admin.ValidateToken(t) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		m := map[string]any{}
		err := decodeBody(w, r, maxAdminBodySize, &m)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if _, ok := admin.Controller.Accesses.Remove(NewAccess().FromMap(m)); ok {
			if err := admin.Controller.Accesses.Write(admin.Controller.Database); err == nil {
				if err := admin.Controller.Accesses.Read(admin.Controller.Database); err == nil {
					admin.BroadcastConfig()
					w.WriteHeader(http.StatusOK)
				} else {
					logError(err)
					w.WriteHeader(http.StatusExpectationFailed)
				}
			} else {
				logError(err)
				w.WriteHeader(http.StatusExpectationFailed)
			}
		}

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (admin *Admin) ValidateToken(sToken string) bool {
	admin.mutex.Lock()
	found := admin.hasToken(sToken)
	admin.mutex.Unlock()

	if !found {
		return false
	}

	token, err := jwt.Parse(sToken, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		return []byte(admin.Controller.Options.secret), nil
	})
	if err != nil {
		return false
	}

	return token.Valid
}

// addToken stores a token until the end of its lifetime and drops the oldest
// ones above the maximum. It returns false when the password was changed after
// passwordChanges was read.
func (admin *Admin) addToken(token string, passwordChanges uint) bool {
	admin.mutex.Lock()
	if admin.passwordChanges != passwordChanges {
		admin.mutex.Unlock()
		return false
	}
	admin.Tokens = append(admin.Tokens, token)
	dropped := []string{}
	if n := len(admin.Tokens) - adminMaxTokens; n > 0 {
		dropped = append(dropped, admin.Tokens[:n]...)
	}
	admin.mutex.Unlock()

	for _, t := range dropped {
		admin.removeToken(t)
	}

	// Does nothing if the session has ended before.
	time.AfterFunc(admin.SessionLifetime, func() { admin.removeToken(token) })

	return true
}

// clearAttempts forgets the failed logins of an address after a good one.
func (admin *Admin) clearAttempts(remoteAddr string) {
	admin.mutex.Lock()
	defer admin.mutex.Unlock()

	delete(admin.Attempts, remoteAddr)
}

// countAttempt counts a login before its password is checked, so that attempts
// made at the same time are all counted. When it is not allowed, first is true
// for the first refused one only. A refused attempt does not extend the delay.
func (admin *Admin) countAttempt(remoteAddr string) (allowed bool, first bool) {
	admin.mutex.Lock()
	defer admin.mutex.Unlock()

	for k, v := range admin.Attempts {
		if time.Since(v.Date) >= admin.AttemptsMaxDelay {
			delete(admin.Attempts, k)
		}
	}

	attempt := admin.Attempts[remoteAddr]
	if attempt == nil {
		attempt = &AdminLoginAttempt{}
		admin.Attempts[remoteAddr] = attempt
	}

	attempt.Count++

	if attempt.Count > admin.AttemptsMax {
		return false, attempt.Count == admin.AttemptsMax+1
	}

	attempt.Date = time.Now()

	return true, false
}

// endOtherSessions ends every session except the one of token, and makes sure
// that a login still being checked against the previous password gets none.
func (admin *Admin) endOtherSessions(token string) {
	admin.mutex.Lock()
	admin.passwordChanges++
	conns := admin.dropTokens(func(t string) bool { return t != token })
	admin.mutex.Unlock()

	for _, c := range conns {
		closeAdminSocket(c.conn)
	}
}

// dropTokens removes the tokens that match, and returns their connections for
// the caller to close. It needs the mutex to be held.
func (admin *Admin) dropTokens(match func(token string) bool) []*AdminConn {
	tokens := []string{}
	for _, t := range admin.Tokens {
		if !match(t) {
			tokens = append(tokens, t)
		}
	}
	admin.Tokens = tokens

	conns := []*AdminConn{}
	for c := range admin.Conns {
		if match(c.token) {
			conns = append(conns, c)
			delete(admin.Conns, c)
		}
	}

	return conns
}

// hasToken needs the mutex to be held.
func (admin *Admin) hasToken(token string) bool {
	for _, t := range admin.Tokens {
		if t == token {
			return true
		}
	}

	return false
}

// register adds a connection, unless its token was removed in the meantime.
func (admin *Admin) register(c *AdminConn) bool {
	admin.mutex.Lock()
	defer admin.mutex.Unlock()

	if !admin.hasToken(c.token) {
		return false
	}

	admin.Conns[c] = true

	return true
}

// removeToken ends a session and closes its connections.
func (admin *Admin) removeToken(token string) {
	admin.mutex.Lock()
	conns := admin.dropTokens(func(t string) bool { return t == token })
	admin.mutex.Unlock()

	for _, c := range conns {
		closeAdminSocket(c.conn)
	}
}

// serveSocket handles an admin websocket. The first message has to be a valid
// token; the connection receives nothing before that.
func (admin *Admin) serveSocket(conn *websocket.Conn) {
	defer conn.Close()

	conn.SetReadLimit(maxAdminMessageSize)
	conn.SetReadDeadline(time.Now().Add(adminAuthTimeout))

	_, b, err := conn.ReadMessage()
	if err != nil {
		return
	}

	c := &AdminConn{conn: conn, token: string(b)}

	if !admin.ValidateToken(c.token) || !admin.register(c) {
		closeAdminSocket(conn)
		return
	}
	defer admin.unregister(c)

	conn.SetReadDeadline(time.Time{})

	for {
		_, b, err := conn.ReadMessage()
		if err != nil {
			return
		}

		if !admin.ValidateToken(string(b)) {
			closeAdminSocket(conn)
			return
		}
	}
}

func (admin *Admin) unregister(c *AdminConn) {
	admin.mutex.Lock()
	delete(admin.Conns, c)
	admin.mutex.Unlock()

	c.conn.Close()
}
