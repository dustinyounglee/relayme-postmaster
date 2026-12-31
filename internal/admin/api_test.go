package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
)

type testDirectory struct{ Directory }

func (testDirectory) List() []engine.Mailbox {
	return []engine.Mailbox{{Address: "hidden@example.test", Enabled: true}}
}

func (testDirectory) Overview() overview.System        { return overview.System{Inbound: "direct"} }
func (testDirectory) ProbeSMTP(context.Context) string { return "unconfigured" }

func (testDirectory) SMTPSettings() overview.RelaySettings { return overview.RelaySettings{} }
func (testDirectory) ChangeSMTP(context.Context, string, *overview.RelayInput, string) string {
	panic("unexpected settings change")
}

func TestConsoleAndAuthorization(t *testing.T) {
	dir := t.TempDir()
	if err := InitToken(dir); err != nil {
		t.Fatal(err)
	}
	if err := InitToken(dir); err == nil {
		t.Fatal("token overwritten")
	}
	data, err := os.ReadFile(filepath.Join(dir, "admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(data))
	h, err := Handler(dir, func() Directory { return testDirectory{} }, nil, nil, testDirectory{})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Postmaster", "1")
		r.Header.Set("Authorization", "Bearer "+token)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		text := w.Body.String()
		if w.Code != want || strings.Contains(text, token) || strings.Contains(text, "hidden@example.test") != (path == "/api/v2/mailboxes" && want == 200) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s status %d", method, path, w.Code)
		}
		return w
	}
	for _, path := range []string{"/", "/admin.js", "/admin.css"} {
		call("GET", path, "", nil, 200)
	}
	call("GET", "/api/v2/overview", "", nil, 401)
	call("GET", "/admin.token", "", nil, 401)
	call("GET", "/api/v2/mailboxes", "", nil, 401)
	body, _ := json.Marshal(map[string]string{"username": "owner", "password": "fixture-only-password", "token": token})
	resp := call("POST", "/api/v2/setup", string(body), nil, 204)
	cookie := resp.Result().Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("insecure cookie")
	}
	call("POST", "/api/v2/setup", string(body), nil, 409)
	call("GET", "/api/v2/mailboxes", "", nil, 401)
	call("GET", "/api/v2/mailboxes", "", cookie, 200)
	call("GET", "/api/v2/overview", "", cookie, 200)
	call("GET", "/api/v2/settings/smtp", "", nil, 401)
	call("GET", "/api/v2/settings/smtp", "", cookie, 200)
	call("PUT", "/api/v2/settings/smtp", "{}", cookie, 403)
	call("DELETE", "/api/v2/settings/smtp", "{}", cookie, 403)
	call("POST", "/api/v2/overview/smtp-test", "", nil, 401)
	call("POST", "/api/v2/overview/smtp-test", `{"host":"other.test"}`, cookie, 400)
	call("POST", "/api/v2/overview/smtp-test", "", cookie, 200)
	for _, b := range []string{`{"admin":true}`, `{} {}`, strings.Repeat(" ", 9000) + `{}`} {
		call("POST", "/api/v2/mailboxes", b, cookie, 400)
	}
	for _, cross := range []bool{true, false} {
		r := httptest.NewRequest("POST", "/api/v2/logout", nil)
		r.AddCookie(cookie)
		if cross {
			r.Header.Set("Origin", "https://different.test")
			r.Header.Set("X-Postmaster", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal("unexpected cross-origin or missing header result", w.Code)
		}
	}
	call("POST", "/api/v2/logout", "", cookie, 204)
	call("GET", "/api/v2/mailboxes", "", cookie, 401)
}
func TestSessionExpiry(t *testing.T) {
	now := time.Now()
	a := access{sessions: map[[32]byte]session{}, now: func() time.Time { return now }}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: sessionName, Value: "fixture"})
	id := cookieID(r)
	for _, tc := range []struct {
		age, idle time.Duration
		ok        bool
	}{{time.Minute, time.Minute, true}, {idleTimeout, idleTimeout, false}, {lifetime, time.Second, false}} {
		a.sessions[id] = session{now.Add(-tc.age), now.Add(-tc.idle), 0}
		if _, ok := a.identity(r); ok != tc.ok {
			t.Fatal(tc)
		}
		if _, exists := a.sessions[id]; exists != tc.ok {
			t.Fatal("stale session not removed")
		}
	}
}
