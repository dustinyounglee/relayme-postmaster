package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
)

// A single process owns the private directory. A validated relay is immutable:
// in-flight DATA can finish on its original relay while a new one is installed.
type managedRelay struct {
	mu       sync.RWMutex
	path     string
	revision string
	active   *SMTPRelay
}

func (s *Server) ConfigureOutbound(mode, path string) error {
	if mode != "managed" {
		var err error
		s.Relay, err = LoadSMTPRelay(mode, path, s.Dir)
		return err
	}
	if !filepath.IsAbs(path) || filepath.Base(path) != "relay.json" {
		return errors.New("managed SMTP requires an absolute PM_SMTP_CONFIG ending in /relay.json")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("managed SMTP directory must be private (0700)")
	}
	data, err := filepath.Abs(s.Dir)
	if err != nil {
		return err
	}
	data, err = filepath.EvalSymlinks(data)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(data, dir); err != nil || filepath.IsLocal(rel) {
		return errors.New("managed SMTP directory must be outside PM_DATA")
	}
	m := &managedRelay{path: filepath.Join(dir, "relay.json"), revision: rand.Text()}
	info, err = os.Lstat(m.path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 65536 {
			return errors.New("invalid managed SMTP file permissions or size")
		}
		f, err := os.Open(m.path)
		if err != nil {
			return err
		}
		defer f.Close()
		var cfg relayConfig
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
			return errors.New("invalid managed SMTP file")
		}
		m.active, err = managedCandidate(cfg)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	s.managed = m
	return nil
}

func (s *Server) activeRelay() *SMTPRelay {
	if s.managed == nil {
		return s.Relay
	}
	s.managed.mu.RLock()
	defer s.managed.mu.RUnlock()
	return s.managed.active
}

func (s *Server) SMTPSettings() overview.RelaySettings {
	m := s.managed
	if m == nil {
		return overview.RelaySettings{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	v := overview.RelaySettings{Editable: true, Revision: m.revision}
	if r := m.active; r != nil {
		v.Host = r.tls.ServerName
		v.Username = r.username
		v.Port = 587
		if r.implicit {
			v.Port = 465
		}
		for addr := range r.senders {
			v.Senders = append(v.Senders, addr)
		}
		slices.Sort(v.Senders)
	}
	return v
}

// Enforce the address policy on each resolved socket, including later SMTP
// submissions. Do not trust a one-time DNS check when saving the form.
func publicSMTP(_ context.Context, _, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := target.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("198.18.0.0/15").Contains(ip) || netip.MustParsePrefix("64:ff9b::/96").Contains(ip) {
		return errors.New("non-public SMTP destination")
	}
	return nil
}

func managedCandidate(cfg relayConfig) (*SMTPRelay, error) {
	if cfg.CA != "" || !(cfg.Port == 465 && cfg.TLS == "implicit" || cfg.Port == 587 && cfg.TLS == "starttls") || net.ParseIP(cfg.Host) != nil || !strings.Contains(cfg.Host, ".") || len(cfg.Host) > 253 {
		return nil, errors.New("invalid public relay")
	}
	for part := range strings.SplitSeq(cfg.Host, ".") {
		if len(part) < 1 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return nil, errors.New("invalid host label")
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return nil, errors.New("invalid hostname")
			}
		}
	}
	r, err := newRelay(cfg)
	if err != nil {
		return nil, err
	}
	r.publicOnly = true
	return r, nil
}

func (s *Server) ChangeSMTP(ctx context.Context, revision string, settings *overview.RelayInput, password string) string {
	return s.changeSMTP(ctx, revision, settings, password, s.probe)
}

func (s *Server) changeSMTP(ctx context.Context, revision string, settings *overview.RelayInput, password string, probe func(context.Context, *SMTPRelay) string) string {
	m := s.managed
	if m == nil {
		return "readonly"
	}
	m.mu.RLock()
	current := m.revision
	m.mu.RUnlock()
	if current != revision {
		return "stale"
	}
	var candidate *SMTPRelay
	var cfg relayConfig
	if settings != nil {
		cfg = relayConfig{Host: strings.ToLower(strings.TrimSpace(settings.Host)), Username: settings.Username, Password: password, Port: settings.Port, TLS: "starttls", Senders: settings.Senders, TimeoutSeconds: 120}
		if cfg.Port == 465 {
			cfg.TLS = "implicit"
		}
		var err error
		candidate, err = managedCandidate(cfg)
		if err != nil {
			return "invalid"
		}
		if result := probe(ctx, candidate); result != "ok" {
			return result
		}
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	return m.commit(revision, cfg, candidate)
}

func (m *managedRelay) commit(revision string, cfg relayConfig, candidate *SMTPRelay) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revision != revision {
		return "stale"
	}
	if candidate == nil {
		if err := os.Remove(m.path); err != nil && !os.IsNotExist(err) {
			return "storage"
		}
	} else {
		f, err := os.CreateTemp(filepath.Dir(m.path), ".smtp-*")
		if err != nil {
			return "storage"
		}
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(cfg)
		if err == nil {
			err = f.Sync()
		}
		if errors.Join(err, f.Close()) != nil {
			return "storage"
		}
		if os.Rename(f.Name(), m.path) != nil {
			return "storage"
		}
	}
	// Rename/remove is already visible. A failed directory sync cannot safely
	// be rolled back, so keep memory aligned with disk and warn the operator.
	if dir, err := os.Open(filepath.Dir(m.path)); err != nil {
		log.Print("SMTP settings: directory open failed after commit")
	} else {
		if err = dir.Sync(); err != nil {
			log.Print("SMTP settings: directory sync failed after commit")
		}
		dir.Close()
	}
	m.active = candidate
	m.revision = rand.Text()
	return "ok"
}
