package admin

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
)

type testDirectory struct{ Directory }

func (testDirectory) List() []engine.Mailbox {
	return []engine.Mailbox{{Address: "hidden@example.test", Enabled: true}}
}

func TestConsoleAndAuthorization(t *testing.T) {
	dir := t.TempDir()
	if _, err := Handler(dir, testDirectory{}); err == nil {
		t.Fatal("missing token accepted")
	}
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
	h, err := Handler(dir, testDirectory{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, auth, body string
		want                     int
	}{
		{"GET", "/", "", "", 200}, {"GET", "/admin.js", "", "", 200}, {"GET", "/admin.css", "", "", 200},
		{"GET", "/api/v2/mailboxes", "wrong", "", 401}, {"GET", "/admin.token", "", "", 401},
		{"GET", "/api/v2/mailboxes", token, "", 200},
		{"POST", "/api/v2/mailboxes", token, `{"admin":true}`, 400},
		{"POST", "/api/v2/mailboxes", token, `{} {}`, 400},
		{"PATCH", "/api/v2/mailboxes/a@example.test", token, strings.Repeat(" ", 9000) + `{}`, 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.auth != "" {
			r.Header.Set("Authorization", "Bearer "+tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != tc.want || strings.Contains(body, token) || strings.Contains(body, "hidden@example.test") != (tc.auth == token && tc.want == 200) || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: unexpected response status=%d", tc.method, tc.path, w.Code)
		}
	}
}
