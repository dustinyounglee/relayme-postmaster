package server

import (
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	submission "github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
)

func TestOverviewRoutes(t *testing.T) {
	t.Setenv("PM_STATUS_DIR", "")
	s := Server{Dir: t.TempDir()}
	if v := s.Overview(); v.Inbound != "direct" || v.Outbound != "none" || v.Snapshot != "unconfigured" || v.Queue != nil || v.Tunnel != "off" {
		t.Fatal(v)
	}
	s.Gateway = &gateway.Client{}
	s.Tunnel = true
	if v := s.Overview(); v.Outbound != "gateway" || v.Tunnel != "disconnected" {
		t.Fatal(v)
	}
	s.Relay = &SMTPRelay{}
	s.tunnelConnected = 1
	if v := s.Overview(); v.Outbound != "smtp" || v.Tunnel != "connected" || v.Inbound != "tunnel" {
		t.Fatal(v)
	}
}

func TestSubmissionHistory(t *testing.T) {
	s := Server{Dir: t.TempDir(), activity: &activity{}}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			s.recordSubmission(&submission.Session{DataTraceID: strconv.Itoa(i)}, submission.Envelope{}, submission.SMTPError{Code: 451}, nil)
			s.Overview()
		})
	}
	wg.Wait()
	s.recordSubmission(&submission.Session{DataTraceID: "last"}, submission.Envelope{}, submission.SMTPError{Code: 250}, errors.New("disconnected"))
	got := s.Overview().Submissions
	if len(got) != 20 || got[0].Trace != "last" || !got[0].ReplyLost || got[0].Code != 250 {
		t.Fatal(got)
	}
	got[0].Trace = "mutated"
	if s.Overview().Submissions[0].Trace != "last" {
		t.Fatal("history not isolated")
	}
}
