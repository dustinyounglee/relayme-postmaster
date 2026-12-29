// Unit tests for the SMTP protocol server.
package smtpserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func TestAuthenticatedSessionDoesNotRequireIdentity(t *testing.T) {
	client, serverConn := net.Pipe()
	defer client.Close()
	var gotMessage string
	s := &Server{
		Hostname: "mx.example.test",
		Authenticator: func(_ context.Context, request AuthRequest) (string, error) {
			if request.Mechanism != AuthPlain || request.Username != "alice" || string(request.Password) != "secret" {
				t.Fatalf("unexpected auth request: %#v", request)
			}
			return "", nil
		},
		OnMail: func(_ context.Context, session *Session, _ MailFrom) error {
			if !session.Authenticated || session.Identity != "" {
				t.Fatalf("unexpected auth state: %#v", session)
			}
			return nil
		},
		OnRcpt: func(_ context.Context, _ *Session, to Recipient) error {
			if to.Address != "bob@example.test" {
				t.Fatalf("recipient = %q", to.Address)
			}
			return nil
		},
		OnData: func(_ context.Context, _ *Session, _ Envelope, reader io.Reader) error {
			body, err := io.ReadAll(reader)
			if err != nil {
				return err
			}
			gotMessage = string(body)
			return nil
		},
	}
	s.defaults()
	go s.handle(serverConn, ListenerOptions{RequireAuth: true, AllowInsecureAuth: true})
	r, w := bufio.NewReader(client), bufio.NewWriter(client)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "EHLO client.example\r\n")
	mustReplyPrefix(t, r, "250-")
	mustReplyPrefix(t, r, "250 ")
	plain := base64.StdEncoding.EncodeToString([]byte("\x00alice\x00secret"))
	mustSend(t, w, "AUTH PLAIN "+plain+"\r\n")
	mustReplyPrefix(t, r, "235 ")
	mustSend(t, w, "MAIL FROM:<alice@example.test>\r\n")
	mustReplyPrefix(t, r, "250 ")
	mustSend(t, w, "RCPT TO:<bob@example.test>\r\n")
	mustReplyPrefix(t, r, "250 ")
	mustSend(t, w, "DATA\r\n")
	mustReplyPrefix(t, r, "354 ")
	mustSend(t, w, "Subject: test\r\n\r\n..hello\r\n.\r\n")
	mustReplyPrefix(t, r, "250 ")
	if gotMessage != "Subject: test\r\n\r\n.hello\r\n" {
		t.Fatalf("message = %q", gotMessage)
	}
	mustSend(t, w, "QUIT\r\n")
	mustReplyPrefix(t, r, "221 ")
}

func TestPort25AllowsUnauthenticatedLocalDelivery(t *testing.T) {
	client, serverConn := net.Pipe()
	defer client.Close()
	accepted := false
	s := &Server{
		OnRcpt: func(_ context.Context, session *Session, to Recipient) error {
			if session.Authenticated {
				t.Fatal("port 25 sender unexpectedly authenticated")
			}
			if to.Address != "local@example.test" {
				return &SMTPError{Code: 550, Enhanced: "5.7.1", Message: "Relaying denied"}
			}
			accepted = true
			return nil
		},
		OnData: func(_ context.Context, _ *Session, _ Envelope, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		},
	}
	s.defaults()
	go s.handle(serverConn, Port25())
	r, w := bufio.NewReader(client), bufio.NewWriter(client)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "HELO remote.example\r\n")
	mustReplyPrefix(t, r, "250 ")
	mustSend(t, w, "MAIL FROM:<sender@example.test>\r\n")
	mustReplyPrefix(t, r, "250 ")
	mustSend(t, w, "RCPT TO:<local@example.test>\r\n")
	mustReplyPrefix(t, r, "250 ")
	if !accepted {
		t.Fatal("local recipient was not accepted")
	}
}

func TestRecipientCallbackSeesCurrentMailTransaction(t *testing.T) {
	client, serverConn := net.Pipe()
	defer client.Close()
	var firstTrace string
	s := &Server{
		OnRcpt: func(_ context.Context, session *Session, _ Recipient) error {
			if session.MailFrom != "sender@example.test" || session.TransactionTraceID == "" {
				t.Errorf("missing current mail transaction: %#v", session)
			}
			if firstTrace == "" {
				firstTrace = session.TransactionTraceID
			} else if firstTrace == session.TransactionTraceID {
				t.Error("RSET did not replace the transaction trace ID")
			}
			return nil
		},
		OnData: func(_ context.Context, _ *Session, _ Envelope, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		},
	}
	s.defaults()
	go s.handle(serverConn, Port25())
	r, w := bufio.NewReader(client), bufio.NewWriter(client)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "HELO remote.example\r\n")
	mustReplyPrefix(t, r, "250 ")
	for i := 0; i < 2; i++ {
		mustSend(t, w, "MAIL FROM:<sender@example.test>\r\n")
		mustReplyPrefix(t, r, "250 ")
		mustSend(t, w, "RCPT TO:<recipient@example.test>\r\n")
		mustReplyPrefix(t, r, "250 ")
		mustSend(t, w, "RSET\r\n")
		mustReplyPrefix(t, r, "250 ")
	}
	mustSend(t, w, "QUIT\r\n")
	mustReplyPrefix(t, r, "221 ")
}

func TestServerRequiresSafeCallbacks(t *testing.T) {
	for _, s := range []*Server{{}, {OnRcpt: func(context.Context, *Session, Recipient) error { return nil }}, {OnData: func(context.Context, *Session, Envelope, io.Reader) error { return nil }}} {
		s.defaults()
		if err := s.validate(Port25()); err == nil {
			t.Fatal("expected required callback validation error")
		}
	}
}

func TestCommandAndExtensionRules(t *testing.T) {
	br := bufio.NewReader(strings.NewReader(strings.Repeat("A", 512)))
	if _, err := readLine(br, 512); !errors.Is(err, errLineTooLong) {
		t.Fatalf("readLine error = %v", err)
	}
	if _, err := parsePath("FROM:<alice@example.test> SIZE=1", "FROM:", true); !errors.Is(err, errUnsupportedParameter) {
		t.Fatalf("parameter error = %v", err)
	}
	for _, test := range []struct {
		address string
		wantErr bool
	}{
		{"alice@example.test", false}, {"\"a@b\"@example.test", false}, {"postmaster", false}, {"Alice <alice@example.test>", true}, {"alice@例子.测试", true}, {"alice..dot@example.test", true},
	} {
		t.Run(test.address, func(t *testing.T) {
			err := validateMailbox(test.address, true)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateMailbox(%q) = %v", test.address, err)
			}
		})
	}
}

func TestEHLORequiredForSTARTTLSAndAuth(t *testing.T) {
	client, serverConn := net.Pipe()
	defer client.Close()
	s := &Server{TLSConfig: &tls.Config{}, Authenticator: func(context.Context, AuthRequest) (string, error) { return "", nil }, OnRcpt: func(context.Context, *Session, Recipient) error { return nil }, OnData: func(context.Context, *Session, Envelope, io.Reader) error { return nil }}
	s.defaults()
	go s.handle(serverConn, Port25())
	r, w := bufio.NewReader(client), bufio.NewWriter(client)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "HELO client.example\r\n")
	mustReplyPrefix(t, r, "250 ")
	mustSend(t, w, "STARTTLS\r\n")
	mustReplyPrefix(t, r, "503 ")
	mustSend(t, w, "AUTH PLAIN\r\n")
	mustReplyPrefix(t, r, "503 ")
}

func TestAuthCancellation(t *testing.T) {
	s := &Server{Authenticator: func(context.Context, AuthRequest) (string, error) {
		t.Fatal("auth callback must not run")
		return "", nil
	}}
	_, err := s.authenticate(context.Background(), bufio.NewReader(strings.NewReader("*\r\n")), bufio.NewWriter(io.Discard), "LOGIN")
	if !errors.Is(err, errAuthCancelled) {
		t.Fatalf("authenticate error = %v", err)
	}
}

func TestSubmissionDefaults(t *testing.T) {
	if Port25().RequireAuth || Port25().RequireTLS {
		t.Fatal("port 25 must accept ordinary MTA delivery")
	}
	if Port465().TLSMode != TLSImplicit || !Port465().RequireAuth {
		t.Fatal("port 465 must be authenticated implicit TLS")
	}
	if Port587().TLSMode != TLSStartTLS || !Port587().RequireTLS || !Port587().RequireAuth {
		t.Fatal("port 587 must require STARTTLS and AUTH")
	}
}

func TestDefaultMaxMessageBytes(t *testing.T) {
	server := &Server{}
	server.defaults()
	if server.MaxMessageBytes != DefaultMaxMessageBytes {
		t.Fatalf("MaxMessageBytes = %d, want %d", server.MaxMessageBytes, DefaultMaxMessageBytes)
	}
	if server.MaxMessageBytes != 150<<20 {
		t.Fatalf("MaxMessageBytes = %d, want 150 MiB", server.MaxMessageBytes)
	}
}

func TestTLSConfigUsesTLS12ByDefault(t *testing.T) {
	s := &Server{TLSConfig: &tls.Config{}}
	if got := s.tlsConfig().MinVersion; got != tls.VersionTLS12 {
		t.Fatalf("minimum TLS version = %d", got)
	}
}

func TestAuthMechanismConfiguration(t *testing.T) {
	s := &Server{AuthMechanisms: []AuthMechanism{AuthPlain}}
	if !s.authEnabled(AuthPlain) || s.authEnabled(AuthLogin) {
		t.Fatal("mechanism allow-list is not enforced")
	}
	_, err := s.authenticate(context.Background(), bufio.NewReader(strings.NewReader("")), bufio.NewWriter(io.Discard), "LOGIN")
	var smtpErr *SMTPError
	if !errors.As(err, &smtpErr) || smtpErr.Code != 504 {
		t.Fatalf("disabled mechanism error = %v", err)
	}
}
func mustSend(t *testing.T, w *bufio.Writer, value string) {
	t.Helper()
	if _, err := w.WriteString(value); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}
func mustReplyPrefix(t *testing.T, r *bufio.Reader, prefix string) {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("reply %q does not start with %q", line, prefix)
	}
}
