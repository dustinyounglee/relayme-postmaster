// Package admin exposes the optional HTTPS mailbox management API.
package admin

import (
	"context"
	"crypto/rand"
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
	"strconv"

	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
)

//go:embed web/index.html web/admin.js web/admin.css
var web embed.FS

type Directory interface {
	EmployeeLogin(string, string) (int64, bool)
	Organization(int64) (engine.Organization, error)
	ChangeOrganization(int64, engine.OrgChange) error
	Inbox(context.Context, int64, string, int64) ([]engine.Letter, io.ReadCloser, error)
	List() []engine.Mailbox
	MailboxDetails(context.Context) ([]engine.MailboxInfo, error)
	SetAlias(string, string, bool) error
	MailboxAudit(context.Context) ([]engine.AuditEntry, error)
	Create(string, string, int64) (engine.Mailbox, error)
	Update(string, *bool, *int64) (engine.Mailbox, error)
	Password(string, string) error
}

// InitToken never prints credentials or overwrites an administrator's key.
func InitToken(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, credentialFile)); !os.IsNotExist(err) {
		return errors.New("administrator already initialized")
	}
	var key [32]byte
	rand.Read(key[:])
	f, err := os.OpenFile(filepath.Join(dir, "admin.token"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(hex.EncodeToString(key[:]) + "\n")
	return errors.Join(err, f.Close())
}

type Runtime interface {
	Overview() overview.System
	ProbeSMTP(context.Context) string
	SMTPSettings() overview.RelaySettings
	ChangeSMTP(context.Context, string, *overview.RelayInput, string) string
}

func Handler(dir string, d func() Directory, setup func(string, string) error, ready func(), runtime Runtime) (http.Handler, error) {
	a, err := newAccess(dir, setup)
	if err != nil {
		return nil, err
	}
	a.ready = ready
	a.directory = d
	files, err := fs.Sub(web, "web")
	if err != nil {
		return nil, err
	}
	assets := http.FileServerFS(files)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/overview", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, runtime.Overview(), nil) })
	mux.HandleFunc("POST /api/v2/overview/smtp-test", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 || r.URL.RawQuery != "" {
			respond(w, 0, nil, engine.ErrInvalid)
			return
		}
		result := runtime.ProbeSMTP(r.Context())
		respond(w, 200, map[string]string{"result": result}, nil)
	})
	const smtpPath = "/api/v2/settings/smtp"
	mux.HandleFunc("GET "+smtpPath, func(w http.ResponseWriter, r *http.Request) { respond(w, 200, runtime.SMTPSettings(), nil) })
	for _, method := range []string{"PUT", "DELETE"} {
		mux.HandleFunc(method+" "+smtpPath, func(w http.ResponseWriter, r *http.Request) {
			if !runtime.SMTPSettings().Editable {
				respond(w, 0, nil, engine.ErrForbidden)
				return
			}
			var in struct {
				Revision string               `json:"revision"`
				Settings *overview.RelayInput `json:"settings"`
				Password string               `json:"password"`
			}
			if !decode(w, r, &in) {
				return
			}
			if in.Revision == "" || (method == "DELETE") != (in.Settings == nil) {
				respond(w, 0, nil, engine.ErrInvalid)
				return
			}
			if in.Settings != nil {
				allowed := map[string]bool{}
				for _, m := range d().List() {
					if m.Enabled {
						allowed[m.Address] = true
					}
				}
				for _, addr := range in.Settings.Senders {
					if !allowed[addr] {
						respond(w, 0, nil, engine.ErrInvalid)
						return
					}
				}
			}
			result := runtime.ChangeSMTP(r.Context(), in.Revision, in.Settings, in.Password)
			log.Printf("administrator SMTP settings method=%s result=%s", method, result)
			respond(w, 200, map[string]string{"result": result}, nil)
		})
	}
	const base = "/api/v2/mailboxes"
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) { respond(w, 200, d().List(), nil) })
	mux.HandleFunc("GET "+base+"/details", func(w http.ResponseWriter, r *http.Request) {
		list, err := d().MailboxDetails(r.Context())
		respond(w, 200, list, err)
	})
	mux.HandleFunc("GET "+base+"/audit", func(w http.ResponseWriter, r *http.Request) {
		list, err := d().MailboxAudit(r.Context())
		respond(w, 200, list, err)
	})
	mux.HandleFunc("PUT "+base+"/{address}/alias", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Alias  string `json:"alias"`
			Active *bool  `json:"active"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.Active == nil {
			respond(w, 0, nil, engine.ErrInvalid)
			return
		}
		respond(w, 204, nil, d().SetAlias(r.PathValue("address"), in.Alias, *in.Active))
	})
	mux.HandleFunc("POST "+base, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Address  string `json:"address"`
			Password string `json:"password"`
			Quota    int64  `json:"quota_bytes"`
		}
		if !decode(w, r, &in) {
			return
		}
		m, err := d().Create(in.Address, in.Password, in.Quota)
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
		m, err := d().Update(r.PathValue("address"), in.Enabled, in.Quota)
		respond(w, 200, m, err)
	})
	mux.HandleFunc("PUT "+base+"/{address}/password", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Password string `json:"password"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, http.StatusNoContent, nil, d().Password(r.PathValue("address"), in.Password))
	})
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
		if r.Method == "GET" && (r.URL.Path == "/" || r.URL.Path == "/admin.js" || r.URL.Path == "/admin.css") {
			assets.ServeHTTP(w, r)
			return
		}
		if r.Method != "GET" && r.Header.Get("X-Postmaster") != "1" {
			http.Error(w, "missing request header", 403)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v2/session":
			a.state(w, r)
			return
		case "POST /api/v2/setup", "POST /api/v2/login":
			a.authenticate(w, r)
			return
		case "POST /api/v2/logout":
			a.logout(w, r)
			return
		}
		uid, ok := a.identity(r)
		if !ok {
			http.Error(w, "unauthorized", 401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v2/org":
			o, err := d().Organization(uid)
			respond(w, 200, o, err)
		case "POST /api/v2/org":
			var c engine.OrgChange
			if !decode(w, r, &c) {
				return
			}
			err := d().ChangeOrganization(uid, c)
			if err == nil && c.Action == "depart" {
				a.mu.Lock()
				for key, s := range a.sessions {
					if s.employee == c.ID {
						delete(a.sessions, key)
					}
				}
				a.mu.Unlock()
			}
			respond(w, 204, nil, err)
		case "GET /api/v2/inbox":
			q := r.URL.Query()
			var mid int64
			if q.Has("message") {
				n, err := strconv.ParseInt(q.Get("message"), 10, 64)
				if err != nil || n <= 0 {
					respond(w, 0, nil, engine.ErrInvalid)
					return
				}
				mid = n
			}
			list, reader, err := d().Inbox(r.Context(), uid, q.Get("address"), mid)
			if err != nil || reader == nil {
				respond(w, 200, list, err)
				return
			}
			defer reader.Close()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="message.eml"`)
			if _, err = io.Copy(w, reader); err != nil {
				panic(http.ErrAbortHandler)
			}
		default:
			if uid != 0 {
				respond(w, 0, nil, engine.ErrForbidden)
				return
			}
			mux.ServeHTTP(w, r)
		}
	})), nil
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
		case errors.Is(err, engine.ErrExpired):
			http.Error(w, "unauthorized", 401)
		case errors.Is(err, engine.ErrForbidden):
			http.Error(w, "forbidden", 403)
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
