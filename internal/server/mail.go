package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/mail"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	submission "github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
	smtp "github.com/emersion/go-smtp"
)

const maxSize = 150 << 20

type Mailbox interface {
	TrackSMTP(net.Conn, context.CancelFunc) (func(string) bool, func())
	Has(string) bool
	Recipient(string) string
	Login(string, string) bool
	Deliver(string, *os.File, int64, string) error
	IMAP(*tls.Conn, *tls.Config)
	Addresses() []string
	Changes() <-chan struct{}
}

type delivery struct {
	mail       Mailbox
	dir        string
	recipients []string
	task       string
}

func (d *delivery) Reset() { d.recipients = nil; d.task = "" }

func (d *delivery) Logout() error { return nil }

var taskID = regexp.MustCompile(`^rm1-[0-9a-f]{64}$`)

func (d *delivery) Mail(_ string, opts *smtp.MailOptions) error {
	d.Reset()
	if opts != nil && opts.Size > maxSize {
		return smtp.ErrDataTooLarge
	}
	if opts != nil && taskID.MatchString(opts.EnvelopeID) {
		d.task = opts.EnvelopeID
	}
	return nil
}

func (d *delivery) Rcpt(addr string, _ *smtp.RcptOptions) error {
	if d.mail.Recipient(addr) == "" {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "Unknown local mailbox"}
	}
	d.recipients = append(d.recipients, addr)
	return nil
}

func (d *delivery) Data(io.Reader) error { return errors.New("LMTP only") }

func (d *delivery) LMTPData(r io.Reader, status smtp.StatusCollector) error {
	temp := &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "Temporary mailbox failure"}
	f, err := os.CreateTemp(d.dir, ".delivery-*")
	if err != nil {
		log.Print(err)
		return temp
	}
	defer os.Remove(f.Name())
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(r, maxSize+1))
	if n > maxSize || errors.Is(err, smtp.ErrDataTooLarge) {
		return smtp.ErrDataTooLarge
	}
	if err != nil {
		log.Print(err)
		return temp
	}
	if n == 0 {
		return &smtp.SMTPError{Code: 554, Message: "Empty message"}
	}
	// An address can occur twice. Return one LMTP reply per accepted RCPT,
	// but do not store two copies for the same mailbox within this transaction.
	results := map[string]error{}
	for _, addr := range d.recipients {
		key := d.mail.Recipient(addr)
		if key == "" {
			status.SetStatus(addr, temp)
			continue
		}
		result, ok := results[key]
		if !ok {
			if err := d.mail.Deliver(addr, f, n, d.task); err != nil {
				log.Printf("LMTP delivery failed: %v", err)
				result = temp
				if errors.Is(err, engine.ErrQuota) {
					result = &smtp.SMTPError{Code: 452, EnhancedCode: smtp.EnhancedCode{4, 2, 2}, Message: "Mailbox full"}
				}
			}
			results[key] = result
		}
		status.SetStatus(addr, result)
	}
	return nil
}

func (s *Server) lmtp() *smtp.Server {
	srv := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) { return &delivery{mail: s.Mail, dir: s.Dir}, nil }))
	srv.Domain = s.Hostname
	srv.LMTP = true
	srv.EnableDSN = true
	// go-smtp checks its reader budget before consuming the DATA terminator.
	// Leave one lookahead byte; Mail and LMTPData enforce the actual limit.
	srv.MaxMessageBytes = maxSize + 1
	srv.MaxRecipients = 100
	srv.ReadTimeout = 10 * time.Minute
	srv.WriteTimeout = 2 * time.Minute
	return srv
}

var senderDenied = &submission.SMTPError{Code: 553, Enhanced: "5.7.1", Message: "Sender must match authenticated mailbox"}

func (s *Server) submission() *submission.Server {
	return &submission.Server{Track: s.Mail.TrackSMTP, Hostname: s.Hostname, TLSConfig: s.TLS, MaxConnections: 64, MaxMessageBytes: maxSize,
		AuthMechanisms: []submission.AuthMechanism{submission.AuthPlain, submission.AuthLogin},
		Authenticator: func(_ context.Context, a submission.AuthRequest) (string, error) {
			if !s.Mail.Login(a.Username, string(a.Password)) {
				return "", &submission.SMTPError{Code: 535, Enhanced: "5.7.8", Message: "Invalid credentials"}
			}
			return strings.ToLower(a.Username), nil
		},
		OnMail: func(_ context.Context, session *submission.Session, from submission.MailFrom) error {
			relay := s.activeRelay()
			if !session.Authenticated || !s.Mail.Has(session.Identity) || !strings.EqualFold(session.Identity, from.Address) || (relay != nil && !relay.senders[strings.ToLower(session.Identity)]) {
				return senderDenied
			}
			return nil
		},
		OnRcpt: func(_ context.Context, session *submission.Session, _ submission.Recipient) error {
			if !session.Authenticated {
				return senderDenied
			}
			return nil
		},
		OnData: s.submit, OnDataReply: s.recordSubmission}
}

func (s *Server) submit(ctx context.Context, session *submission.Session, env submission.Envelope, r io.Reader) error {
	if !session.Authenticated || !s.Mail.Has(session.Identity) {
		return senderDenied
	}
	// Validate the displayed identity as well as MAIL FROM, then replay the
	// original bytes, including any body bytes read ahead by the header parser.
	var prefix bytes.Buffer
	msg, err := mail.ReadMessage(bufio.NewReader(io.TeeReader(io.LimitReader(r, 256<<10), &prefix)))
	if err != nil || len(msg.Header["From"]) != 1 || (!bytes.Contains(prefix.Bytes(), []byte("\r\n\r\n")) && !bytes.Contains(prefix.Bytes(), []byte("\n\n"))) {
		return senderDenied
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || !strings.EqualFold(from.Address, session.Identity) {
		return senderDenied
	}
	recipients := make([]string, len(env.Recipients))
	for i, r := range env.Recipients {
		recipients[i] = r.Address
	}
	body := io.MultiReader(&prefix, r)
	if relay := s.activeRelay(); relay != nil {
		if !relay.senders[strings.ToLower(session.Identity)] || !strings.EqualFold(session.Identity, env.From.Address) || len(recipients) == 0 {
			return senderDenied
		}
		for _, name := range []string{"Sender", "Resent-From", "Resent-Sender"} {
			for _, v := range msg.Header[name] {
				addr, err := mail.ParseAddress(v)
				if err != nil || !strings.EqualFold(addr.Address, session.Identity) {
					return senderDenied
				}
			}
		}
		for _, name := range []string{"Bcc", "Resent-Bcc"} {
			for _, v := range msg.Header[name] {
				if strings.TrimSpace(v) != "" {
					return &submission.SMTPError{Code: 554, Enhanced: "5.6.0", Message: "Use envelope recipients for blind copies"}
				}
			}
		}
		return relay.submit(ctx, s.Dir, session.Identity, recipients, body)
	}
	if s.managed != nil {
		return relayUnavailable
	}
	err = s.Gateway.Submit(ctx, session.Identity, recipients, body)
	if errors.Is(err, gateway.ErrRejected) {
		return &submission.SMTPError{Code: 550, Enhanced: "5.7.1", Message: "Gateway rejected submission"}
	}
	if err != nil {
		log.Printf("submission: %v", err)
		return &submission.SMTPError{Code: 451, Enhanced: "4.4.1", Message: "Gateway unavailable"}
	}
	return nil
}
