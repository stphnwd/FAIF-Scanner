package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

const (
	testPassword = "test-password"
	testKey      = "test-upload-key"
)

func newTestController(t *testing.T) *Controller {
	t.Helper()

	dir := t.TempDir()

	controller := NewController(&Config{
		BaseDir: dir,
		DbType:  DbTypeSqlite,
		DbFile:  filepath.Join(dir, "test.db"),
	})
	t.Cleanup(func() { controller.Database.Sql.Close() })

	if err := controller.Options.Read(controller.Database); err != nil {
		t.Fatal(err)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	controller.Options.adminPassword = string(hash)
	controller.Options.secret = "test-secret"
	controller.Options.MaxClients = 10

	controller.Apikeys.List = []*Apikey{{Ident: "test", Key: testKey, Systems: "*"}}

	if err := controller.Admin.Start(); err != nil {
		t.Fatal(err)
	}

	return controller
}

func login(controller *Controller, password string, remoteAddr string, forwardedFor string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"password": password})
	r := httptest.NewRequest(http.MethodPost, "/api/admin/login", bytes.NewReader(b))
	r.RemoteAddr = remoteAddr
	if forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", forwardedFor)
	}
	w := httptest.NewRecorder()
	controller.Admin.LoginHandler(w, r)
	return w
}

func loginToken(t *testing.T, controller *Controller) string {
	t.Helper()

	w := login(controller, testPassword, "192.0.2.10:1000", "")
	if w.Code != http.StatusOK {
		t.Fatalf("login: got status %d", w.Code)
	}

	var m struct{ Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil || m.Token == "" {
		t.Fatalf("login: no token in %q", w.Body.String())
	}
	return m.Token
}

func dial(t *testing.T, server *httptest.Server) *websocket.Conn {
	t.Helper()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func newAdminServer(t *testing.T, controller *Controller) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(controller.Admin.ConfigHandler))
	t.Cleanup(server.Close)
	return server
}

// receives reports whether a configuration arrives on conn while the server
// keeps sending updates.
func receives(controller *Controller, conn *websocket.Conn) bool {
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				controller.Admin.BroadcastConfig()
			}
		}
	}()

	conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	_, b, err := conn.ReadMessage()

	close(stop)
	<-done

	return err == nil && bytes.Contains(b, []byte("apiKeys"))
}

func TestAdminSocketNoToken(t *testing.T) {
	controller := newTestController(t)
	conn := dial(t, newAdminServer(t, controller))

	if receives(controller, conn) {
		t.Fatal("a connection without a token received the configuration")
	}
}

func TestAdminSocketWrongToken(t *testing.T) {
	controller := newTestController(t)
	conn := dial(t, newAdminServer(t, controller))

	if err := conn.WriteMessage(websocket.TextMessage, []byte("wrong")); err != nil {
		t.Fatal(err)
	}

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()

	// The admin page returns to its login form on this code only.
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("want close code 1000, got %v", err)
	}
}

func TestAdminSocketValidToken(t *testing.T) {
	controller := newTestController(t)
	token := loginToken(t, controller)
	conn := dial(t, newAdminServer(t, controller))

	if err := conn.WriteMessage(websocket.TextMessage, []byte(token)); err != nil {
		t.Fatal(err)
	}
	if !receives(controller, conn) {
		t.Fatal("a connection with a valid token received nothing")
	}
}

func TestAdminSocketLogoutCloses(t *testing.T) {
	controller := newTestController(t)
	token := loginToken(t, controller)
	conn := dial(t, newAdminServer(t, controller))

	conn.WriteMessage(websocket.TextMessage, []byte(token))
	if !receives(controller, conn) {
		t.Fatal("a connection with a valid token received nothing")
	}

	r := httptest.NewRequest(http.MethodPost, "/api/admin/logout", nil)
	r.Header.Set("Authorization", token)
	w := httptest.NewRecorder()
	controller.Admin.LogoutHandler(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("logout: got status %d", w.Code)
	}

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Fatalf("want close code 1000 after logout, got %v", err)
			}
			return
		}
	}
}

func TestAdminConcurrentUse(t *testing.T) {
	controller := newTestController(t)
	server := newAdminServer(t, controller)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			w := login(controller, testPassword, fmt.Sprintf("192.0.2.%d:1000", i+1), "")
			var m struct{ Token string }
			json.Unmarshal(w.Body.Bytes(), &m)

			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()

			conn.WriteMessage(websocket.TextMessage, []byte(m.Token))
			for j := 0; j < 5; j++ {
				controller.Admin.BroadcastConfig()
				controller.Admin.ValidateToken(m.Token)
			}
		}(i)
	}
	wg.Wait()
}

func TestLoginDelayIsTenMinutes(t *testing.T) {
	if got := NewAdmin(nil).AttemptsMaxDelay; got != 10*time.Minute {
		t.Fatalf("got %v, want 10m", got)
	}
}

func TestLoginLimitIgnoresForwardedAddress(t *testing.T) {
	controller := newTestController(t)

	for i := 1; i <= 3; i++ {
		login(controller, "wrong", "192.0.2.1:1000", fmt.Sprintf("198.51.100.%d", i))
	}

	if w := login(controller, testPassword, "192.0.2.1:1000", "198.51.100.99"); w.Code != http.StatusUnauthorized {
		t.Fatalf("after three failures from one address: got status %d, want 401", w.Code)
	}
	if w := login(controller, testPassword, "192.0.2.2:1000", ""); w.Code != http.StatusOK {
		t.Fatalf("another address: got status %d, want 200", w.Code)
	}
	if w := login(controller, testPassword, "192.0.2.1:1000", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("a login elsewhere lifted the limit: got status %d, want 401", w.Code)
	}
}

func TestLoginLimitExpires(t *testing.T) {
	controller := newTestController(t)
	controller.Admin.AttemptsMaxDelay = 300 * time.Millisecond

	for i := 0; i < 3; i++ {
		login(controller, "wrong", "192.0.2.1:1000", "")
	}
	if w := login(controller, testPassword, "192.0.2.1:1000", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("within the delay: got status %d, want 401", w.Code)
	}

	time.Sleep(400 * time.Millisecond)

	if w := login(controller, testPassword, "192.0.2.1:1000", ""); w.Code != http.StatusOK {
		t.Fatalf("after the delay: got status %d, want 200", w.Code)
	}
}

func TestLoginSuccessResetsCount(t *testing.T) {
	controller := newTestController(t)

	for i := 0; i < 5; i++ {
		login(controller, "wrong", "192.0.2.1:1000", "")
		if w := login(controller, testPassword, "192.0.2.1:1000", ""); w.Code != http.StatusOK {
			t.Fatalf("round %d: got status %d, want 200", i, w.Code)
		}
	}
}

func TestLoginBodyLimit(t *testing.T) {
	controller := newTestController(t)

	w := login(controller, strings.Repeat("x", 1<<20), "192.0.2.1:1000", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400", w.Code)
	}
}

type field struct{ name, value string }

func callFields(fields ...field) []field {
	return append([]field{
		{"audioName", "call.m4a"},
		{"dateTime", "2026-01-02T03:04:05Z"},
		{"system", "1"},
		{"talkgroup", "100"},
	}, fields...)
}

// countingReader counts what the handler reads and never ends early.
type countingReader struct {
	io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += int64(n)
	return n, err
}

func upload(handler http.HandlerFunc, first []field, audioSize int, last []field) (*httptest.ResponseRecorder, int64) {
	var head, tail bytes.Buffer

	mw := multipart.NewWriter(&head)
	for _, f := range first {
		mw.WriteField(f.name, f.value)
	}
	mw.CreateFormFile("audio", "call.m4a")

	fmt.Fprint(&tail, "\r\n")
	mw2 := multipart.NewWriter(&tail)
	mw2.SetBoundary(mw.Boundary())
	for _, f := range last {
		mw2.WriteField(f.name, f.value)
	}
	mw2.Close()

	body := &countingReader{Reader: io.MultiReader(&head, io.LimitReader(zeros{}, int64(audioSize)), &tail)}

	r := httptest.NewRequest(http.MethodPost, "/", body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	handler(w, r)
	return w, body.n
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

const trMeta = `{"talkgroup":100,"start_time":1767323045,"freq":851000000}`

func uploadHandlers(controller *Controller) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"call-upload":                controller.Api.CallUploadHandler,
		"trunk-recorder-call-upload": controller.Api.TrunkRecorderCallUploadHandler,
	}
}

func TestUploadAccepted(t *testing.T) {
	const size = 90 << 20 // the largest real call seen is about 85 MB

	controller := newTestController(t)
	for name, handler := range uploadHandlers(controller) {
		t.Run(name, func(t *testing.T) {
			w, _ := upload(handler, nil, size, callFields(field{"meta", trMeta}, field{"key", testKey}))
			if w.Code != http.StatusOK {
				t.Fatalf("got status %d: %s", w.Code, w.Body.String())
			}
			if call := <-controller.Ingest; len(call.Audio) != size {
				t.Fatalf("got %d bytes of audio, want %d", len(call.Audio), size)
			}
		})
	}
}

func TestUploadTooLarge(t *testing.T) {
	controller := newTestController(t)
	for name, handler := range uploadHandlers(controller) {
		t.Run(name, func(t *testing.T) {
			w, _ := upload(handler, callFields(field{"key", testKey}), 200<<20, []field{{"meta", trMeta}})
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("got status %d, want 413", w.Code)
			}
			if len(controller.Ingest) != 0 {
				t.Fatal("the call was imported")
			}
		})
	}
}

func TestUploadTooManyParts(t *testing.T) {
	controller := newTestController(t)

	var many []field
	for i := 0; i < 1000; i++ {
		many = append(many, field{"extra", "x"})
	}

	for name, handler := range uploadHandlers(controller) {
		t.Run(name, func(t *testing.T) {
			w, _ := upload(handler, many, 1000, callFields(field{"meta", trMeta}, field{"key", testKey}))
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("got status %d, want 413", w.Code)
			}
		})
	}
}

func TestUploadWrongKeyStopsReading(t *testing.T) {
	controller := newTestController(t)
	for name, handler := range uploadHandlers(controller) {
		t.Run(name, func(t *testing.T) {
			w, n := upload(handler, callFields(field{"key", "wrong"}), 10<<20, []field{{"meta", trMeta}})
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("got status %d, want 401", w.Code)
			}
			if n > 1<<20 {
				t.Fatalf("read %d bytes after a wrong key", n)
			}
		})
	}
}

func TestListenerMessageLimit(t *testing.T) {
	controller := newTestController(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			(&Client{}).Init(controller, r, conn)
		}
	}))
	t.Cleanup(server.Close)

	// A selection of 10,000 talkgroups is far above any real one.
	selection := map[string]bool{}
	for i := 0; i < 10000; i++ {
		selection[fmt.Sprint(100000+i)] = true
	}
	b, _ := json.Marshal([]any{"LFM", map[string]any{"1": selection}})

	conn := dial(t, server)
	conn.WriteMessage(websocket.TextMessage, b)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("a large selection of %d bytes was refused: %v", len(b), err)
	}

	conn = dial(t, server)
	conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), 4<<20))
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("want close code 1009, got %v", err)
	}
}
