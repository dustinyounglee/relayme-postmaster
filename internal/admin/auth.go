package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	credentialFile = "administrator.json"
	sessionName    = "__Host-pm-session"
	lifetime       = 8 * time.Hour
	idleTimeout    = 30 * time.Minute
)

var username = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{2,63}$`)

type credential struct {
	User string `json:"username"`
	Hash string `json:"hash"`
}

func readCredential(dir string) (credential, error) {
	var c credential
	b, err := os.ReadFile(filepath.Join(dir, credentialFile))
	if err != nil {
		return c, err
	}
	if json.Unmarshal(b, &c) != nil || !username.MatchString(c.User) {
		return c, errors.New("invalid administrator file")
	}
	_, err = bcrypt.Cost([]byte(c.Hash))
	return c, err
}

func newCredential(user, pass string) (credential, error) {
	if !username.MatchString(user) || len(pass) < 12 || len(pass) > 72 || strings.TrimSpace(pass) == "" || strings.ContainsAny(pass, "\r\n\x00") {
		return credential{}, errors.New("invalid administrator name or password")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), 12)
	return credential{user, string(hash)}, err
}

func saveCredential(dir string, c credential) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".new-admin-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, credentialFile))
}

// Reset requires physical access to the locked, stopped instance.
func Reset(dir, pass string) error {
	old, err := readCredential(dir)
	if err != nil {
		return err
	}
	c, err := newCredential(old.User, pass)
	if err != nil {
		return err
	}
	return saveCredential(dir, c)
}

type session struct {
	created, last time.Time
	employee      int64
}
type failures struct {
	since time.Time
	count int
}
type access struct {
	directory func() Directory
	mu        sync.Mutex
	ready     func()
	dir       string
	cred      credential
	token     [32]byte
	setup     func(string, string) error
	sessions  map[[32]byte]session
	failures  map[string]failures
	now       func() time.Time
}

func newAccess(dir string, setup func(string, string) error) (*access, error) {
	a := &access{dir: dir, setup: setup, sessions: make(map[[32]byte]session), failures: make(map[string]failures), now: time.Now}
	c, err := readCredential(dir)
	if err == nil {
		if setup != nil {
			return nil, errors.New("administrator exists but mailbox data is missing; restore the volume")
		}
		a.cred = c
		return a, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	log.Print("Administrator setup required: read admin.token in the private data directory")
	path := filepath.Join(dir, "admin.token")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err = InitToken(dir); err != nil {
			return nil, err
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(b))
	if _, err = hex.DecodeString(token); err != nil || len(token) != 64 {
		return nil, errors.New("invalid admin.token")
	}
	a.token = sha256.Sum256([]byte(token))
	return a, nil
}

func cookieID(r *http.Request) [32]byte {
	c, err := r.Cookie(sessionName)
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(c.Value))
}

func setCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: sessionName, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (a *access) identity(r *http.Request) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := cookieID(r)
	s, ok := a.sessions[id]
	now := a.now()
	if !ok || now.Sub(s.created) >= lifetime || now.Sub(s.last) >= idleTimeout {
		delete(a.sessions, id)
		return 0, false
	}
	s.last = now
	a.sessions[id] = s
	return s.employee, true
}

func (a *access) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	setup := a.cred.User == ""
	first := setup && a.setup != nil
	a.mu.Unlock()
	uid, ok := a.identity(r)
	if ok && uid != 0 {
		_, err := a.directory().Organization(uid)
		ok = err == nil
	}
	respond(w, 200, map[string]bool{"setup": setup, "first_mailbox": first, "authenticated": ok}, nil)
}

func (a *access) logout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	delete(a.sessions, cookieID(r))
	a.mu.Unlock()
	setCookie(w, "", -1)
	w.WriteHeader(204)
}

func (a *access) authenticate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User         string `json:"username"`
		Password     string `json:"password"`
		Token        string `json:"token"`
		Address      string `json:"address"`
		MailPassword string `json:"mail_password"`
	}
	if !decode(w, r, &in) {
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	a.mu.Lock()
	defer a.mu.Unlock()
	installing := r.URL.Path == "/api/v2/setup"
	if installing != (a.cred.User == "") {
		http.Error(w, "invalid setup state", 409)
		return
	}
	now := a.now()
	for k, v := range a.failures {
		if now.Sub(v.since) >= 5*time.Minute {
			delete(a.failures, k)
		}
	}
	f := a.failures[ip]
	if f.count >= 5 || f.count == 0 && len(a.failures) >= 1024 {
		w.Header().Set("Retry-After", "300")
		http.Error(w, "try later", 429)
		return
	}
	reject := func() {
		if f.count == 0 {
			f.since = now
		}
		f.count++
		a.failures[ip] = f
		http.Error(w, "invalid credentials", 401)
	}
	var employee int64
	if installing {
		got := sha256.Sum256([]byte(in.Token))
		if subtle.ConstantTimeCompare(got[:], a.token[:]) != 1 {
			reject()
			return
		}
		c, err := newCredential(in.User, in.Password)
		if err != nil {
			http.Error(w, "invalid administrator", 400)
			return
		}
		if a.setup != nil {
			if in.Address == "" || in.MailPassword == in.Password {
				http.Error(w, "invalid mailbox", 400)
				return
			}
			if err = a.setup(in.Address, in.MailPassword); err != nil {
				respond(w, 0, nil, err)
				return
			}
			a.setup = nil
		}
		if err = saveCredential(a.dir, c); err != nil {
			log.Printf("administrator persistence: %v", err)
			http.Error(w, "cannot save administrator", 500)
			return
		}
		a.cred = c
		if a.ready != nil {
			a.ready()
		}
		a.token = [32]byte{}
		if err = os.Remove(filepath.Join(a.dir, "admin.token")); err != nil {
			log.Print("remove obsolete initialization file: ", err)
		}
	} else if strings.HasPrefix(in.User, "@") {
		var ok bool
		employee, ok = a.directory().EmployeeLogin(strings.TrimPrefix(in.User, "@"), in.Password)
		if !ok || employee <= 0 {
			reject()
			return
		}
	} else if len(in.Password) > 72 || bcrypt.CompareHashAndPassword([]byte(a.cred.Hash), []byte(in.Password)) != nil || in.User != a.cred.User {
		reject()
		return
	}
	delete(a.failures, ip)
	delete(a.sessions, cookieID(r))
	var oldest [32]byte
	var oldestTime time.Time
	for id, s := range a.sessions {
		if oldestTime.IsZero() || s.last.Before(oldestTime) {
			oldest = id
			oldestTime = s.last
		}
	}
	if len(a.sessions) >= 32 {
		delete(a.sessions, oldest)
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	a.sessions[sha256.Sum256([]byte(token))] = session{now, now, employee}
	setCookie(w, token, int(lifetime.Seconds()))
	w.WriteHeader(204)
}
