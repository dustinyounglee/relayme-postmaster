// Package admin exposes the optional HTTPS mailbox management API.
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
)

//go:embed web/index.html web/admin.js web/admin.css
var web embed.FS

type Directory interface {
	List() []engine.Mailbox
	Create(string, string, int64) (engine.Mailbox, error)
	Update(string, *bool, *int64) (engine.Mailbox, error)
	Password(string, string) error
}

// InitToken never prints credentials or overwrites an administrator's key.
func InitToken(dir string) error {
	var key [32]byte
	rand.Read(key[:])
	f, err := os.OpenFile(filepath.Join(dir, "admin.token"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(hex.EncodeToString(key[:]) + "\n")
	return errors.Join(err, f.Close())
}

func Handler(dir string, d Directory) (http.Handler, error) {
	b, err := os.ReadFile(filepath.Join(dir, "admin.token"))
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(b))
	if _, err := hex.DecodeString(token); err != nil || len(token) != 64 {
		return nil, errors.New("admin.token must contain a 32-byte hex key")
	}
	expected := sha256.Sum256([]byte("Bearer " + token))
	files, err := fs.Sub(web, "web")
	if err != nil {
		return nil, err
	}
	assets := http.FileServerFS(files)
	mux := http.NewServeMux()
	const base = "/api/v2/mailboxes"
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) { respond(w, 200, d.List(), nil) })
	mux.HandleFunc("POST "+base, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Address  string `json:"address"`
			Password string `json:"password"`
			Quota    int64  `json:"quota_bytes"`
		}
		if !decode(w, r, &in) {
			return
		}
		m, err := d.Create(in.Address, in.Password, in.Quota)
		respond(w, 201, m, err)
	})
	mux.HandleFunc("PATCH "+base+"/{address}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled *bool  `json:"enabled"`
			Quota   *int64 `json:"quota_bytes"`
		}
		if !decode(w, r, &in) {
			return
		}
		m, err := d.Update(r.PathValue("address"), in.Enabled, in.Quota)
		respond(w, 200, m, err)
	})
	mux.HandleFunc("PUT "+base+"/{address}/password", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Password string `json:"password"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, http.StatusNoContent, nil, d.Password(r.PathValue("address"), in.Password))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
		if r.Method == "GET" && (r.URL.Path == "/" || r.URL.Path == "/admin.js" || r.URL.Path == "/admin.css") {
			assets.ServeHTTP(w, r)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(expected[:], got[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", 401)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid JSON request", 400)
		return false
	}
	return true
}

func respond(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		switch {
		case errors.Is(err, engine.ErrInvalid):
			http.Error(w, engine.ErrInvalid.Error(), 400)
		case errors.Is(err, engine.ErrMissing):
			http.Error(w, engine.ErrMissing.Error(), 404)
		case errors.Is(err, engine.ErrConflict):
			http.Error(w, engine.ErrConflict.Error(), 409)
		default:
			log.Printf("mailbox management: %v", err)
			http.Error(w, "mailbox operation failed", 500)
		}
		return
	}
	if status == 204 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
