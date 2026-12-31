package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	stdsmtp "net/smtp"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	"github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
	smtp "github.com/emersion/go-smtp"
	"github.com/hashicorp/yamux"
)

const address = "sales@example.test"
const raw = "From: sales@example.test\r\nTo: sales@example.test\r\nSubject: integration\r\n\r\nhello\r\n"

type inbox struct {
	Mailbox
	received chan string
}

func (m inbox) TrackSMTP(net.Conn, context.CancelFunc) (func(string) bool, func()) {
	return func(string) bool { return true }, func() {}
}
func (m inbox) Login(user, pass string) bool { return user == address && pass == "fixture" }

func (m inbox) Recipient(addr string) string {
	if m.Has(addr) {
		return addr
	}
	return ""
}

func (m inbox) Has(addr string) bool { return addr == address }

func (m inbox) Deliver(addr string, f *os.File, n int64, task string) error {
	b, err := io.ReadAll(io.NewSectionReader(f, 0, n))
	if err == nil {
		m.received <- string(b)
	}
	return err
}

func TestSignedGatewayAndTunnel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	var pub ed25519.PublicKey
	streams := make(chan *yamux.Session, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/instances/register" {
			var in map[string]string
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["registration_secret"] != "fixture" {
				w.WriteHeader(403)
				return
			}
			pub, _ = base64.RawURLEncoding.DecodeString(in["public_key"])
			w.WriteHeader(201)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		h := r.Header
		sig, _ := base64.RawURLEncoding.DecodeString(h.Get("X-Gateway-Signature"))
		canonical := fmt.Sprintf("%s\n%s\n%s\n%s\n%x", r.Method, r.URL.EscapedPath(), h.Get("X-Gateway-Timestamp"), h.Get("X-Gateway-Nonce"), sha256.Sum256(b))
		if len(pub) != 32 || h.Get("X-Gateway-Instance") != "fixture" || !ed25519.Verify(pub, []byte(canonical), sig) {
			t.Error("invalid signature")
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/outbound/messages":
			r.Body = io.NopCloser(bytes.NewReader(b))
			f, _, err := r.FormFile("message")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			msg, _ := io.ReadAll(f)
			if string(msg) != raw || r.FormValue("mail_from") != address || r.FormValue("rcpt_to") != address {
				t.Error("submission changed")
			}
			w.WriteHeader(202)
		case "/v1/instances/lmtp-tunnel":
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			peer, err := yamux.Client(websocket.NetConn(ctx, ws, websocket.MessageBinary), nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer peer.Close()
			streams <- peer
			select {
			case <-ctx.Done():
			case <-peer.CloseChan():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// Trust this in-process fixture's CA without disabling TLS verification.
	original := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = original }()
	reg := fmt.Sprintf(`{"gateway_url":%q,"instance_code":"fixture","registration_secret":"fixture","platform":"debian12-amd64"}`, srv.URL)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.WriteFile(filepath.Join(dir, "registration.json"), []byte(reg), 0600))
	check(gateway.Register(ctx, dir))
	if gateway.Register(ctx, dir) == nil {
		t.Fatal("identity overwritten")
	}
	client, err := gateway.Open(dir)
	check(err)
	box := inbox{received: make(chan string, 1)}
	s := Server{Gateway: client, Mail: box, Dir: dir, Hostname: "mail.example.test", DeliveryTLS: &tls.Config{Certificates: srv.TLS.Certificates}}
	s.TLS = s.DeliveryTLS
	sub := s.submission()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	defer l.Close()
	defer sub.Close()
	go sub.Serve(l, smtpserver.Port465())
	tlsConfig := &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "127.0.0.1"}
	conn, err := tls.Dial("tcp", l.Addr().String(), tlsConfig)
	check(err)
	defer conn.Close()
	check(conn.SetDeadline(time.Now().Add(8 * time.Second)))
	sender, err := stdsmtp.NewClient(conn, "127.0.0.1")
	check(err)
	defer sender.Close()
	check(sender.Auth(stdsmtp.PlainAuth("", address, "fixture", "127.0.0.1")))
	check(sender.Mail(address))
	check(sender.Rcpt(address))
	data, err := sender.Data()
	check(err)
	_, err = io.WriteString(data, raw)
	check(err)
	check(data.Close())
	check(sender.Quit())
	// An explicitly selected offline SMTP relay must not submit to the working
	// Gateway above. The Gateway would accept this exact fixture with a 202.
	offline, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	check(offline.Close())
	relayServer := s
	relayServer.Relay = &SMTPRelay{addr: offline.Addr().String(), timeout: time.Second, senders: map[string]bool{address: true}}
	err = relayServer.submit(ctx, &smtpserver.Session{Authenticated: true, Identity: address}, smtpserver.Envelope{From: smtpserver.MailFrom{Address: address}, Recipients: []smtpserver.Recipient{{Address: address}}}, bytes.NewBufferString(raw))
	if err != relayUnavailable {
		t.Fatalf("expected relay-only failure, got %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.serveTunnel(ctx) }()
	var peer *yamux.Session
	select {
	case peer = <-streams:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stream, err := peer.Open()
	check(err)
	defer stream.Close()
	tlsConn := tls.Client(stream, &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "127.0.0.1"})
	check(tlsConn.HandshakeContext(ctx))
	c := smtp.NewClientLMTP(tlsConn)
	defer c.Close()
	check(c.Hello("gateway"))
	check(c.Mail("sender@example.test", nil))
	check(c.Rcpt(address, nil))
	w, err := c.Data()
	check(err)
	_, err = io.WriteString(w, raw)
	check(err)
	results, err := w.CloseWithLMTPResponse()
	check(err)
	if results[address] == nil || <-box.received != raw {
		t.Fatal("LMTP payload or response mismatch")
	}
	check(c.Quit())
	cancel()
	select {
	case err = <-done:
		check(err)
	case <-time.After(4 * time.Second):
		t.Fatal("tunnel shutdown stalled")
	}
}
