package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	"github.com/dustinyounglee/relayme-postmaster/internal/smtpserver"
	"golang.org/x/net/netutil"
)

type Server struct {
	managed                        *managedRelay
	activity                       *activity
	tunnelConnected                int32
	Ready                          <-chan Mailbox
	AdminAddr                      string
	Admin                          http.Handler
	Dir, Hostname                  string
	IMAPS, SMTPS, Submission, LMTP string
	TLS, DeliveryTLS               *tls.Config
	AllowedGateway                 netip.Addr
	Tunnel                         bool
	Mail                           Mailbox
	Gateway                        *gateway.Client
	Relay                          *SMTPRelay
}

func (s *Server) Run(ctx context.Context) error {
	s.activity = &activity{}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.Tunnel && s.Gateway == nil {
		return errors.New("tunnel requires registered Gateway identity")
	}
	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			l.Close()
		}
	}
	defer closeAll()
	addresses := []string{s.IMAPS, s.SMTPS, s.Submission}
	if !s.Tunnel {
		addresses = append(addresses, s.LMTP)
	}
	if s.Admin != nil {
		addresses = append(addresses, s.AdminAddr)
	}
	for _, addr := range addresses {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		listeners = append(listeners, l)
	}
	if !s.Tunnel && !listeners[3].Addr().(*net.TCPAddr).IP.IsLoopback() && !s.AllowedGateway.IsValid() {
		return errors.New("non-loopback LMTP requires PM_GATEWAY_IP")
	}

	fail := make(chan error, 5)
	var wg sync.WaitGroup
	launch := func(fn func() error) { wg.Go(func() { fail <- fn() }) }
	var api *http.Server
	if s.Admin != nil {
		log.Printf("HTTPS mailbox admin listening on %s", listeners[len(listeners)-1].Addr())
		api = &http.Server{Handler: s.Admin, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
		launch(func() error { return api.Serve(tls.NewListener(listeners[len(listeners)-1], s.TLS)) })
	}
	if s.Ready != nil {
		select {
		case s.Mail = <-s.Ready:
		case <-ctx.Done():
			closeAll()
			api.Shutdown(context.Background())
			wg.Wait()
			return nil
		case err := <-fail:
			closeAll()
			api.Shutdown(context.Background())
			wg.Wait()
			return err
		}
	}
	smtp := s.submission()
	launch(func() error { return s.serveIMAP(ctx, listeners[0]) })
	launch(func() error { return smtp.Serve(listeners[1], smtpserver.Port465()) })
	launch(func() error { return smtp.Serve(listeners[2], smtpserver.Port587()) })
	if s.Tunnel {
		launch(func() error { return s.serveTunnel(ctx) })
	} else {
		launch(func() error { return s.serveDelivery(ctx, sourceListener{listeners[3], s.AllowedGateway}) })
	}
	if s.Gateway != nil {
		wg.Go(func() { s.Gateway.ReportLoop(ctx, s.Mail.Addresses, s.Mail.Changes(), s.Tunnel) })
	}
	log.Printf("postmaster-v2 ready: IMAPS=%s SMTPS=%s STARTTLS=%s tunnel=%t", listeners[0].Addr(), listeners[1].Addr(), listeners[2].Addr(), s.Tunnel)
	var err error
	select {
	case <-ctx.Done():
	case err = <-fail:
		if err == nil {
			err = errors.New("listener exited unexpectedly")
		}
	}
	cancel()
	closeAll()
	if api != nil {
		api.Shutdown(context.Background())
	}
	smtp.Close()
	smtp.Shutdown(context.Background())
	wg.Wait()
	return err
}

// Direct LMTP has no password; TLS authenticates us to the Gateway, not the reverse.
type sourceListener struct {
	net.Listener
	ip netip.Addr
}

func (l sourceListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		remote := conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
		if remote == l.ip.Unmap() || (!l.ip.IsValid() && remote.IsLoopback()) {
			return conn, nil
		}
		conn.Close()
	}
}

func (s *Server) serveIMAP(ctx context.Context, l net.Listener) error {
	var sessions sync.WaitGroup
	defer sessions.Wait()
	limited := netutil.LimitListener(l, 256)
	for {
		c, err := limited.Accept()
		if err != nil {
			return err
		}
		sessions.Go(func() {
			defer c.Close()
			stop := context.AfterFunc(ctx, func() { c.Close() })
			defer stop()
			s.Mail.IMAP(tls.Server(c, s.TLS), s.TLS)
		})
	}
}

// Close accepted connections on shutdown as well as the listening socket.
type contextListener struct {
	net.Listener
	ctx context.Context
}
type contextConn struct {
	net.Conn
	stop func() bool
}

func (c *contextConn) Close() error { c.stop(); return c.Conn.Close() }

func (l contextListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &contextConn{c, context.AfterFunc(l.ctx, func() { c.Close() })}, nil
}

func (s *Server) serveDelivery(ctx context.Context, l net.Listener) error {
	srv := s.lmtp()
	limited := netutil.LimitListener(l, 32)
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	err := srv.Serve(tls.NewListener(contextListener{limited, ctx}, s.DeliveryTLS))
	// Wait for DATA handlers before shutting down the account store.
	srv.Shutdown(context.Background())
	return err
}

func (s *Server) serveTunnel(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		l, err := s.Gateway.Tunnel(ctx)
		if err == nil {
			atomic.StoreInt32(&s.tunnelConnected, 1)
			log.Print("Gateway LMTP tunnel connected")
			started := time.Now()
			err = s.serveDelivery(ctx, l)
			atomic.StoreInt32(&s.tunnelConnected, 0)
			l.Close()
			if time.Since(started) > time.Minute {
				delay = time.Second
			}
		}
		if ctx.Err() != nil {
			break
		}
		log.Printf("tunnel disconnected: %v; reconnect in %s", err, delay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
	return nil
}

func LoadTLS(cert, key string) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("load TLS: %w", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}
