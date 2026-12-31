// Package engine owns the one process-wide Mox configuration and mailbox store.
// It never starts Mox's SMTP, outbound queue, admin or web listeners.
package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	imapserver "github.com/dustinyounglee/relayme-postmaster/internal/moximap"
	"github.com/mjl-/mox/config"
	"github.com/mjl-/mox/mlog"
	mox "github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/store"
	"xmjl.nl/sconf"
)

var ErrEmpty = errors.New("no mailboxes: enable setup or run mailbox-set first")
var ErrQuota = errors.New("mailbox over quota")
var domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var localRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.+-]{0,63}$`)

func valid(addr string) bool {
	local, domain, ok := strings.Cut(addr, "@")
	parsed, err := mail.ParseAddress(addr)
	return ok && err == nil && parsed.Address == addr && localRE.MatchString(local) && len(domain) <= 253 && domainRE.MatchString(domain)
}

func account(addr string) string { return fmt.Sprintf("u%x", sha256.Sum256([]byte(addr))) }

var (
	ErrInvalid  = errors.New("invalid mailbox, password or quota")
	ErrConflict = errors.New("mailbox already exists")
	ErrMissing  = errors.New("mailbox not found")
)

type Engine struct {
	sessions sessions
	log      mlog.Log
	mu       sync.RWMutex
	db       *sql.DB
	list     []Mailbox
	users    map[string]bool
	aliases  map[string]aliasRecord
	changed  chan struct{}
	stop     func()
}

func dynamic(list []Mailbox) config.Dynamic {
	d := config.Dynamic{Accounts: map[string]config.Account{}, Domains: map[string]config.Domain{}}
	for _, m := range list {
		_, domain, _ := strings.Cut(m.Address, "@")
		d.Domains[domain] = config.Domain{}
		a := config.Account{Domain: domain, QuotaMessageSize: m.QuotaBytes, Destinations: map[string]config.Destination{m.Address: {}}}
		if !m.Enabled {
			a.LoginDisabled = "Disabled by administrator"
		}
		d.Accounts[account(m.Address)] = a
	}
	return d
}

// writeFile publishes a complete private file, never a partial config.
func writeFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

// Open expects exclusive access to dir. Only the first CLI invocation needs
// a temporary disabled account to bootstrap Mox's required postmaster.
func Open(ctx context.Context, dir, hostname, address, password string) (*Engine, error) {
	if !domainRE.MatchString(hostname) || len(hostname) > 253 {
		return nil, errors.New("invalid PM_HOSTNAME")
	}
	address = strings.ToLower(address)
	if address != "" && (!valid(address) || !validPassword(password)) {
		return nil, ErrInvalid
	}
	db, list, err := openDirectory(dir)
	if err != nil {
		return nil, err
	}
	e := &Engine{log: mlog.New("postmaster", nil), db: db, list: list, users: map[string]bool{}, changed: make(chan struct{}, 1)}
	success := false
	defer func() {
		if !success {
			e.Close()
		}
	}()
	initial := list
	if len(initial) == 0 {
		if address == "" {
			return nil, ErrEmpty
		}
		initial = []Mailbox{{Address: address}}
	}
	for _, m := range list {
		e.users[m.Address] = m.Enabled
	}
	if err = e.loadAliases(); err != nil {
		return nil, err
	}
	mox.ConfigStaticPath = filepath.Join(dir, "mox.conf")
	mox.ConfigDynamicPath = filepath.Join(dir, "domains.conf")
	static := fmt.Sprintf("DataDir: mail\nUser: 1000\nLogLevel: info\nHostname: %s\nListeners:\n\tlocal:\n\t\tIPs:\n\t\t\t- 127.0.0.1\n\t\tIMAP:\n\t\t\tEnabled: true\nPostmaster:\n\tAccount: %s\n\tMailbox: postmaster\n", hostname, account(initial[0].Address))
	var buf bytes.Buffer
	if err = sconf.Write(&buf, dynamic(initial)); err != nil {
		return nil, err
	}
	if err = writeFile(mox.ConfigStaticPath, []byte(static)); err != nil {
		return nil, err
	}
	if err = writeFile(mox.ConfigDynamicPath, buf.Bytes()); err != nil {
		return nil, err
	}
	if err = errors.Join(mox.LoadConfig(ctx, e.log, false, false)...); err != nil {
		return nil, err
	}
	store.MsgFilesPerDirShiftSet(13)
	// Mox Close sends a stop message to its cleaner even after context cancellation.
	if err = store.Init(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	e.stop = store.Switchboard()
	if address == "" {
		e.StartAuthCache()
	} else {
		if _, exists := e.users[address]; exists {
			err = e.Password(address, password)
		} else {
			_, err = e.Create(address, password, 0)
		}
		if err != nil {
			return nil, err
		}
	}
	success = true
	return e, nil
}

func (e *Engine) StartAuthCache() { store.StartAuthCache() }

func (e *Engine) Close() {
	if e.stop != nil {
		e.stop()
		store.Close()
		mox.ShutdownCancel()
		mox.ContextCancel()
	}
	e.db.Close()
}

func (e *Engine) List() []Mailbox { e.mu.RLock(); defer e.mu.RUnlock(); return slices.Clone(e.list) }

func (e *Engine) Changes() <-chan struct{} { return e.changed }

func (e *Engine) Addresses() []string {
	var addresses []string
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, m := range e.list {
		if m.Enabled {
			addresses = append(addresses, m.Address)
		}
	}
	for alias, v := range e.aliases {
		if v.active && e.users[v.target] {
			addresses = append(addresses, alias)
		}
	}
	slices.Sort(addresses)
	return addresses
}

func (e *Engine) Has(addr string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.users[strings.ToLower(addr)]
}

func (e *Engine) Login(addr, password string) bool {
	addr = strings.ToLower(addr)
	if !e.Has(addr) {
		return false
	}
	a, _, err := store.OpenEmailAuth(e.log, addr, password, true)
	if err != nil {
		return false
	}
	a.Close()
	return e.Has(addr)
}

func (e *Engine) IMAP(c *tls.Conn, cfg *tls.Config) {
	bind, release := e.sessions.track(c.NetConn(), nil)
	defer release()
	imapserver.ServeTLSConn("local", c, cfg, bind)
}

func validPassword(p string) bool {
	return len(p) >= 8 && len(p) <= 72 && !strings.ContainsAny(p, "\r\n\x00")
}

func (e *Engine) setPassword(addr, password string) error {
	a, err := store.OpenAccount(e.log, account(addr), false)
	if err != nil {
		return err
	}
	defer a.Close()
	return a.SetPassword(e.log, password)
}

func (e *Engine) Password(addr, password string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	addr = strings.ToLower(addr)
	if _, ok := e.users[addr]; !ok {
		return ErrMissing
	}
	if !validPassword(password) {
		return ErrInvalid
	}
	return e.resetPassword(addr, password)
}

func (e *Engine) publish(list []Mailbox) error {
	defer mox.Conf.DynamicLockUnlock()()
	return mox.WriteDynamicLocked(context.Background(), e.log, dynamic(list))
}

func (e *Engine) Create(addr, password string, quota int64) (Mailbox, error) {
	addr = strings.ToLower(addr)
	if !valid(addr) || !validPassword(password) || quota < 0 {
		return Mailbox{}, ErrInvalid
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.users[addr]; ok {
		return Mailbox{}, ErrConflict
	}
	if _, ok := e.aliases[addr]; ok {
		return Mailbox{}, ErrConflict
	}
	m := Mailbox{Address: addr, QuotaBytes: quota}
	next := append(slices.Clone(e.list), m)
	// First make the account known to Mox without permitting a login. Neither
	// SQLite nor the live recipient list publishes a half-provisioned mailbox.
	if err := e.publish(next); err != nil {
		return Mailbox{}, err
	}
	if err := e.setPassword(addr, password); err != nil {
		return Mailbox{}, errors.Join(err, e.publish(e.list))
	}
	m.Enabled = true
	next[len(next)-1] = m
	return m, e.save(next, m, true)
}

func (e *Engine) Update(addr string, enabled *bool, quota *int64) (Mailbox, error) {
	if enabled == nil && quota == nil || quota != nil && *quota < 0 {
		return Mailbox{}, ErrInvalid
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	addr = strings.ToLower(addr)
	next := slices.Clone(e.list)
	for i, m := range next {
		if m.Address != addr {
			continue
		}
		if enabled != nil {
			m.Enabled = *enabled
		}
		if quota != nil {
			m.QuotaBytes = *quota
		}
		next[i] = m
		return m, e.save(next, m, false)
	}
	return Mailbox{}, ErrMissing
}

// Serialize all writers. SQLite is authoritative on restart; undo an in-memory
// config change if persistence fails. Credentials never enter SQLite.
func (e *Engine) save(next []Mailbox, m Mailbox, creating bool) (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, e.publish(e.list))
		}
	}()
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO mailboxes(address,enabled,quota_bytes) VALUES(?,?,?) ON CONFLICT(address) DO UPDATE SET enabled=excluded.enabled,quota_bytes=excluded.quota_bytes`, m.Address, m.Enabled, m.QuotaBytes); err != nil {
		return err
	}
	if err = e.publish(next); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	notify := creating || e.users[m.Address] != m.Enabled
	e.list = next
	e.users[m.Address] = m.Enabled
	if !m.Enabled {
		e.sessions.revoke(account(m.Address))
	}
	if notify {
		select {
		case e.changed <- struct{}{}:
		default:
		}
	}
	return nil
}

func (e *Engine) Deliver(addr string, f *os.File, size int64, task string) error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	addr = e.recipient(addr)
	if addr == "" {
		return errors.New("unknown mailbox")
	}
	a, err := store.OpenAccount(e.log, account(addr), true)
	if err != nil {
		return err
	}
	defer a.Close()
	msg := store.Message{Size: size, Received: time.Now()}
	a.WithWLock(func() { err = e.deliverOnce(a, &msg, f, task) })
	if errors.Is(err, store.ErrOverQuota) {
		return ErrQuota
	}
	return err
}
