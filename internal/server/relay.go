package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	submission "github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
	"github.com/emersion/go-sasl"
	smtp "github.com/emersion/go-smtp"
)

// SMTPRelay is deliberately independent of the inbound Gateway identity.
type SMTPRelay struct {
	addr, username, password string
	implicit                 bool
	publicOnly               bool
	tls                      *tls.Config
	senders                  map[string]bool
	timeout                  time.Duration
}

// LoadSMTPRelay never reads credentials from the mail volume (which is backed up).
func LoadSMTPRelay(mode, path, data string) (*SMTPRelay, error) {
	switch mode {
	case "", "gateway":
		if path != "" {
			return nil, errors.New("PM_SMTP_CONFIG requires PM_OUTBOUND=smtp or managed")
		}
		return nil, nil
	case "smtp":
	default:
		return nil, errors.New("PM_OUTBOUND must be gateway, smtp or managed")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("PM_SMTP_CONFIG must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	root, err := filepath.Abs(data)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(root, real); err == nil && (rel == "." || filepath.IsLocal(rel)) {
		return nil, errors.New("SMTP credentials must be outside PM_DATA")
	}
	f, err := os.Open(real)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() > 65536 || (runtime.GOOS != "windows" && stat.Mode().Perm()&0077 != 0) {
		return nil, errors.New("SMTP config must be a private regular file (0600)")
	}
	var cfg relayConfig
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	invalid := errors.New("invalid SMTP relay configuration")
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || len(cfg.Senders) == 0 {
		return nil, invalid
	}
	return newRelay(cfg)
}

type relayConfig struct {
	Host, TLS, Username, Password, CA string
	Port                              int
	Senders                           []string
	TimeoutSeconds                    int
}

func newRelay(cfg relayConfig) (*SMTPRelay, error) {
	invalid := errors.New("invalid SMTP relay configuration")
	if len(cfg.Senders) == 0 {
		return nil, invalid
	}
	if cfg.Host == "" || strings.ContainsAny(cfg.Host, "/ \t\r\n") || cfg.Port < 1 || cfg.Port > 65535 {
		return nil, invalid
	}
	if cfg.Username == "" || cfg.Password == "" || strings.ContainsAny(cfg.Username+cfg.Password, "\x00\r\n") {
		return nil, invalid
	}
	if cfg.TLS != "implicit" && cfg.TLS != "starttls" {
		return nil, invalid
	}
	if cfg.TimeoutSeconds == 0 {
		cfg.TimeoutSeconds = 120
	}
	if cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > 300 {
		return nil, invalid
	}
	r := &SMTPRelay{
		addr:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		username: cfg.Username, password: cfg.Password,
		implicit: cfg.TLS == "implicit",
		tls:      &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.Host},
		senders:  map[string]bool{}, timeout: time.Duration(cfg.TimeoutSeconds) * time.Second,
	}
	if cfg.CA != "" {
		pem, err := os.ReadFile(cfg.CA)
		if err != nil {
			return nil, err
		}
		r.tls.RootCAs = x509.NewCertPool()
		if !r.tls.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid SMTP relay CA")
		}
	}
	for _, addr := range cfg.Senders {
		parsed, err := mail.ParseAddress(addr)
		if err != nil || parsed.Address != addr {
			return nil, invalid
		}
		r.senders[strings.ToLower(addr)] = true
	}
	return r, nil
}

var relayUnavailable = &submission.SMTPError{Code: 451, Enhanced: "4.4.1", Message: "SMTP relay unavailable"}

// Never expose upstream reply text or credentials. AUTH and TLS failures are
// operational problems, not permanent failures of a user's message.
func relayReply(err error) error {
	var reply *smtp.SMTPError
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
		if reply.Code == 552 {
			return &submission.SMTPError{Code: 552, Enhanced: "5.3.4", Message: "Relay message size limit exceeded"}
		}
		return &submission.SMTPError{Code: 550, Enhanced: "5.7.1", Message: "SMTP relay rejected submission"}
	}
	return relayUnavailable
}

func (r *SMTPRelay) submit(ctx context.Context, dir, from string, to []string, body io.Reader) error {
	// Finish reading DATA before opening the upstream transaction. A truncated
	// upload or local size failure must never submit a partial message.
	f, err := os.CreateTemp(dir, ".submit-*")
	if err != nil {
		return relayUnavailable
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(body, maxSize+1))
	if err != nil {
		var local *submission.SMTPError
		if errors.As(err, &local) {
			return local
		}
		return relayUnavailable
	}
	if n > maxSize {
		return &submission.SMTPError{Code: 552, Enhanced: "5.3.4", Message: "Message too large"}
	}
	err = r.withClient(ctx, func(c *smtp.Client) error {
		if limit, ok := c.MaxMessageSize(); ok && limit > 0 && n > int64(limit) {
			return relayReply(&smtp.SMTPError{Code: 552})
		}
		if err := c.Mail(from, &smtp.MailOptions{Size: n}); err != nil {
			return relayReply(err)
		}
		// All RCPTs must succeed before DATA; closing discards a partial envelope.
		for _, addr := range to {
			if err := c.Rcpt(addr, nil); err != nil {
				return relayReply(err)
			}
		}
		data, err := c.Data()
		if err != nil {
			return relayReply(err)
		}
		if _, err = io.CopyN(data, io.NewSectionReader(f, 0, n), n); err != nil {
			return relayUnavailable
		}
		if err = data.Close(); err != nil {
			return relayReply(err)
		}
		return nil
	})
	var local *submission.SMTPError
	if err != nil && !errors.As(err, &local) {
		return relayUnavailable
	}
	return err
}

// Both the admin probe and real submissions use the same mandatory TLS and
// authentication flow. Never expose remote reply text in the management API.
var (
	errConnect   = errors.New("connect")
	errHandshake = errors.New("tls")
	errMechanism = errors.New("mechanism")
	errLogin     = errors.New("auth")
)

func (r *SMTPRelay) withClient(ctx context.Context, use func(*smtp.Client) error) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	dialer := net.Dialer{Timeout: 15 * time.Second}
	if r.publicOnly {
		dialer.ControlContext = publicSMTP
	}
	conn, err := dialer.DialContext(ctx, "tcp", r.addr)
	if err != nil {
		return errConnect
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var c *smtp.Client
	if r.implicit {
		secure := tls.Client(conn, r.tls)
		if secure.HandshakeContext(ctx) != nil {
			return errHandshake
		}
		c = smtp.NewClient(secure)
	} else {
		c, err = smtp.NewClientStartTLS(conn, r.tls)
		if err != nil {
			return errHandshake
		}
	}
	if err := c.Hello("localhost"); err != nil {
		return errHandshake
	}
	var auth sasl.Client
	switch {
	case c.SupportsAuth("PLAIN"):
		auth = sasl.NewPlainClient("", r.username, r.password)
	case c.SupportsAuth("LOGIN"):
		auth = sasl.NewLoginClient(r.username, r.password)
	default:
		return errMechanism
	}
	if c.Auth(auth) != nil {
		return errLogin
	}
	return use(c)
}
