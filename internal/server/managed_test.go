package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
	"github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
)

func TestManagedRelay(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	private := t.TempDir()
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(private, "relay.json")
	s := &Server{Dir: dir, activity: &activity{}, Mail: inbox{}, Gateway: &gateway.Client{}}
	if err := s.ConfigureOutbound("managed", path); err != nil {
		t.Fatal(err)
	}
	if s.Overview().Outbound != "none" {
		t.Fatal("fallback")
	}
	old := s.SMTPSettings().Revision
	settings := &overview.RelayInput{Host: "smtp.example.test", Port: 465, Username: "fixture", Senders: []string{address}}
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", cert.TLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan string, 1)
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				rd := bufio.NewReader(c)
				fmt.Fprint(c, "220 fixture\r\n")
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					switch {
					case strings.HasPrefix(line, "EHLO "):
						fmt.Fprint(c, "250-fixture\r\n250 AUTH PLAIN\r\n")
					case strings.HasPrefix(line, "AUTH PLAIN "):
						v, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(line, "AUTH PLAIN ")))
						if string(v) != "\x00fixture\x00fixture-password" {
							fmt.Fprint(c, "535 invalid\r\n")
							return
						}
						fmt.Fprint(c, "235 ok\r\n")
					case strings.HasPrefix(line, "MAIL FROM:"), strings.HasPrefix(line, "RCPT TO:"):
						fmt.Fprint(c, "250 ok\r\n")
					case line == "DATA\r\n":
						fmt.Fprint(c, "354 go\r\n")
						var body strings.Builder
						for {
							v, err := rd.ReadString('\n')
							if err != nil {
								return
							}
							if v == ".\r\n" {
								break
							}
							body.WriteString(v)
						}
						received <- body.String()
						fmt.Fprint(c, "250 queued\r\n")
						return
					default:
						return
					}
				}
			}()
		}
	}()
	// Substitute only the transport destination in this test. The stored settings
	// stay public-only, including when loaded by a fresh process.
	probe := func(ctx context.Context, r *SMTPRelay) string {
		r.publicOnly = false
		r.addr = listener.Addr().String()
		r.tls = cert.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		r.tls.ServerName = "127.0.0.1"
		s.activity.next = time.Time{}
		return s.probe(ctx, r)
	}
	if got := s.changeSMTP(ctx, old, settings, "fixture-password", probe); got != "ok" {
		t.Fatal(got)
	}
	session := &smtpserver.Session{Authenticated: true, Identity: address}
	env := smtpserver.Envelope{From: smtpserver.MailFrom{Address: address}, Recipients: []smtpserver.Recipient{{Address: address}}}
	if err = s.submit(ctx, session, env, strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if got := <-received; got != raw {
		t.Fatal("changed message")
	}
	active := s.activeRelay()
	rev := s.SMTPSettings().Revision
	if got := s.changeSMTP(ctx, rev, settings, "wrong", probe); got != "auth" || active != s.activeRelay() {
		t.Fatal("bad password replaced relay", got)
	}
	// A filesystem failure after verification must not replace the live route.
	s.managed.path = filepath.Join(private, "missing", "relay.json")
	if got := s.changeSMTP(ctx, rev, settings, "fixture-password", probe); got != "storage" || s.activeRelay() != active || s.SMTPSettings().Revision != rev {
		t.Fatal("storage failure changed route", got)
	}
	s.managed.path = path
	if got := s.ChangeSMTP(ctx, old, nil, ""); got != "stale" {
		t.Fatal(got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(err)
	}
	restart := &Server{Dir: dir, Gateway: &gateway.Client{}}
	if err = restart.ConfigureOutbound("managed", path); err != nil {
		t.Fatal(err)
	}
	view := restart.SMTPSettings()
	b, _ := json.Marshal(view)
	if view.Host != settings.Host || !restart.activeRelay().publicOnly || restart.activeRelay().password != "fixture-password" || strings.Contains(string(b), "fixture-password") {
		t.Fatal("invalid restart or redaction")
	}
	if got := restart.ChangeSMTP(ctx, view.Revision, nil, ""); got != "ok" || restart.Overview().Outbound != "none" {
		t.Fatal(got)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("credential file remains")
	}
}

func TestManagedRestrictions(t *testing.T) {
	for _, host := range []string{"127.0.0.1:465", "[::1]:587", "[::ffff:10.0.0.1]:465", "169.254.169.254:587", "192.168.0.1:465", "[fd00::1]:465"} {
		if publicSMTP(t.Context(), "tcp", host, nil) == nil {
			t.Fatal(host)
		}
	}
	if publicSMTP(t.Context(), "tcp", "1.1.1.1:465", nil) != nil {
		t.Fatal("public IP rejected")
	}
	s := Server{Dir: t.TempDir()}
	if s.ConfigureOutbound("managed", filepath.Join(s.Dir, "relay.json")) == nil {
		t.Fatal("mail volume accepted")
	}
	for _, host := range []string{"127.0.0.1", "foo.bar/", "smtp.example.test:25", "localhost", ".foo", "a..com"} {
		if _, err := managedCandidate(relayConfig{Host: host, Port: 465, TLS: "implicit", Username: "user", Password: "fixture", Senders: []string{address}}); err == nil {
			t.Fatal(host)
		}
	}
}
