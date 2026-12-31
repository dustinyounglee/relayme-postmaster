package server

import (
	"context"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
	submission "github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
	smtp "github.com/emersion/go-smtp"
)

func (s *Server) OutboundMode() string {
	if s.activeRelay() != nil {
		return "smtp"
	}
	if s.managed == nil && s.Gateway != nil {
		return "gateway"
	}
	return "none"
}

func (s *Server) Overview() overview.System {
	v := overview.System{Inbound: "direct", Outbound: s.OutboundMode(), Tunnel: "off", Disk: overview.Storage(s.Dir)}
	if s.Tunnel {
		v.Inbound = "tunnel"
		v.Tunnel = "disconnected"
		if atomic.LoadInt32(&s.tunnelConnected) == 1 {
			v.Tunnel = "connected"
		}
	} else {
		v.Snapshot, v.Queue = overview.Read(os.Getenv("PM_STATUS_DIR"), time.Now())
		if v.Queue != nil {
			v.Inbound = v.Queue.Mode
		}
	}
	if s.activity != nil {
		s.activity.mu.Lock()
		v.Submissions = slices.Clone(s.activity.recent)
		s.activity.mu.Unlock()
	}
	return v
}

type activity struct {
	mu      sync.Mutex
	recent  []overview.Submission
	probing bool
	next    time.Time
}

func (s *Server) recordSubmission(session *submission.Session, _ submission.Envelope, reply submission.SMTPError, writeErr error) {
	a := s.activity
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entry := overview.Submission{At: time.Now().Unix(), Trace: session.DataTraceID, Code: reply.Code, ReplyLost: writeErr != nil}
	a.recent = append([]overview.Submission{entry}, a.recent[:min(len(a.recent), 19)]...)
}

func (s *Server) ProbeSMTP(ctx context.Context) string {
	return s.probe(ctx, s.activeRelay())
}

func (s *Server) probe(ctx context.Context, relay *SMTPRelay) string {
	if relay == nil {
		return "unconfigured"
	}
	a := s.activity
	a.mu.Lock()
	if a.probing || time.Now().Before(a.next) {
		a.mu.Unlock()
		return "busy"
	}
	a.probing = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.probing = false
		a.next = time.Now().Add(10 * time.Second)
		a.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, min(15*time.Second, relay.timeout))
	defer cancel()
	err := relay.withClient(ctx, func(*smtp.Client) error { return nil })
	if ctx.Err() != nil {
		return "timeout"
	}
	switch err {
	case nil:
		return "ok"
	case errHandshake:
		return "tls"
	case errMechanism:
		return "mechanism"
	case errLogin:
		return "auth"
	default:
		return "connect"
	}
}
