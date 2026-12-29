// Integration tests for the SMTP protocol server.
package smtpserver

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestImplicitTLSOverTCP(t *testing.T) {
	config, roots := testTLSConfig(t)
	server, addr := startTestServer(t, Port465(), config)
	_ = server
	conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: roots, ServerName: "mx.example.test", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "EHLO client.example\r\n")
	mustReadEHLO(t, r, true, false)
	mustAuthenticate(t, r, w)
	mustDeliver(t, r, w)
}

func TestStartTLSOverTCP(t *testing.T) {
	config, roots := testTLSConfig(t)
	_, addr := startTestServer(t, Port587(), config)
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	r, w := bufio.NewReader(raw), bufio.NewWriter(raw)
	mustReplyPrefix(t, r, "220 ")
	mustSend(t, w, "EHLO client.example\r\n")
	mustReadEHLO(t, r, false, true)
	mustSend(t, w, "MAIL FROM:<alice@example.test>\r\n")
	mustReplyPrefix(t, r, "530 ")
	mustSend(t, w, "STARTTLS\r\n")
	mustReplyPrefix(t, r, "220 ")
	conn := tls.Client(raw, &tls.Config{RootCAs: roots, ServerName: "mx.example.test", MinVersion: tls.VersionTLS12})
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	r, w = bufio.NewReader(conn), bufio.NewWriter(conn)
	mustSend(t, w, "EHLO client.example\r\n")
	mustReadEHLO(t, r, true, false)
	mustAuthenticate(t, r, w)
	mustDeliver(t, r, w)
}

func TestShutdownWaitsForActiveSession(t *testing.T) {
	config, _ := testTLSConfig(t)
	server, addr := startTestServer(t, Port25(), config)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Shutdown(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned while session was active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not finish after session closed")
	}
}

func TestConfigurationAndReplySafety(t *testing.T) {
	validCallbacks := func() *Server {
		return &Server{OnRcpt: func(context.Context, *Session, Recipient) error { return nil }, OnData: func(context.Context, *Session, Envelope, io.Reader) error { return nil }}
	}
	for _, options := range []ListenerOptions{{TLSMode: TLSMode(99)}, {RequireAuth: true}, {AllowInsecureAuth: true}} {
		s := validCallbacks()
		s.defaults()
		err := s.validate(options)
		if options.AllowInsecureAuth {
			if err != nil {
				t.Fatalf("explicit insecure AUTH was rejected: %v", err)
			}
		} else if err == nil {
			t.Fatalf("invalid options %#v were accepted", options)
		}
	}
	if got := replyForError(&SMTPError{Code: 550, Message: "bad\r\n250 injected"}); got.Code != 451 {
		t.Fatalf("unsafe callback response = %#v", got)
	}
}

func TestEnvelopeParsingBoundaries(t *testing.T) {
	for _, test := range []struct {
		input string
		ok    bool
	}{
		{"FROM:<\"a>b\"@example.test>", true},
		{"FROM:<user@[192.0.2.1]>", true},
		{"FROM:<user@[IPv6:2001:db8::1]>", true},
		{"FROM:<user@[not-an-ip]>", false},
		{"FROM:<user@[IPv6:not-an-ip]>", false},
		{"FROM:<" + strings.Repeat("a", 65) + "@example.test>", false},
	} {
		_, err := parsePath(test.input, "FROM:", true)
		if (err == nil) != test.ok {
			t.Fatalf("parsePath(%q) error = %v", test.input, err)
		}
	}
}

func FuzzParsePath(f *testing.F) {
	for _, seed := range []string{"FROM:<a@example.test>", "FROM:<\"a>b\"@example.test>", "FROM:<>", "FROM:<a@[127.0.0.1]>"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		_, _ = parsePath(input, "FROM:", true)
	})
}

func startTestServer(t *testing.T, options ListenerOptions, config *tls.Config) (*Server, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		Hostname:  "mx.example.test",
		TLSConfig: config,
		Authenticator: func(_ context.Context, request AuthRequest) (string, error) {
			if request.Mechanism != AuthPlain || request.Username != "alice" || string(request.Password) != "secret" {
				return "", &SMTPError{Code: 535, Enhanced: "5.7.8", Message: "Authentication credentials invalid"}
			}
			return "alice", nil
		},
		OnRcpt: func(_ context.Context, session *Session, recipient Recipient) error {
			if !session.TLS || (!session.Authenticated && options.RequireAuth) || recipient.Address != "bob@example.test" {
				return &SMTPError{Code: 550, Enhanced: "5.7.1", Message: "Relaying denied"}
			}
			return nil
		},
		OnData: func(_ context.Context, _ *Session, _ Envelope, body io.Reader) error {
			_, err := io.Copy(io.Discard, body)
			return err
		},
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener, options) }()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case err := <-done:
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("Serve error = %v", err)
			}
		case <-time.After(time.Second):
			t.Error("Serve did not return")
		}
	})
	return server, listener.Addr().String()
}

func testTLSConfig(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mx.example.test"}, DNSNames: []string{"mx.example.test"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return &tls.Config{Certificates: []tls.Certificate{certificate}}, roots
}

func mustReadEHLO(t *testing.T, reader *bufio.Reader, wantAuth, wantStartTLS bool) {
	t.Helper()
	var lines []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
		if strings.HasPrefix(line, "250 ") {
			break
		}
		if !strings.HasPrefix(line, "250-") {
			t.Fatalf("invalid EHLO reply %q", line)
		}
	}
	joined := strings.Join(lines, "")
	if strings.Contains(joined, "AUTH ") != wantAuth || strings.Contains(joined, "STARTTLS") != wantStartTLS {
		t.Fatalf("EHLO reply %q, want auth=%v starttls=%v", joined, wantAuth, wantStartTLS)
	}
}

func mustAuthenticate(t *testing.T, reader *bufio.Reader, writer *bufio.Writer) {
	t.Helper()
	plain := base64.StdEncoding.EncodeToString([]byte("\x00alice\x00secret"))
	mustSend(t, writer, "AUTH PLAIN "+plain+"\r\n")
	mustReplyPrefix(t, reader, "235 ")
}

func mustDeliver(t *testing.T, reader *bufio.Reader, writer *bufio.Writer) {
	t.Helper()
	mustSend(t, writer, "MAIL FROM:<alice@example.test>\r\n")
	mustReplyPrefix(t, reader, "250 ")
	mustSend(t, writer, "RCPT TO:<bob@example.test>\r\n")
	mustReplyPrefix(t, reader, "250 ")
	mustSend(t, writer, "DATA\r\nhello\r\n.\r\n")
	mustReplyPrefix(t, reader, "354 ")
	mustReplyPrefix(t, reader, "250 ")
}
