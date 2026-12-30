// Package smtpserver implements the receiving side of SMTP as specified by
// RFC 5321. Routing and persistence are supplied by the application's callbacks.
package smtpserver

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

type TLSMode uint8

const (
	TLSDisabled TLSMode = iota
	TLSStartTLS
	TLSImplicit
	DefaultMaxMessageBytes int64 = 150 << 20
)

type ListenerOptions struct {
	TLSMode           TLSMode
	RequireTLS        bool
	RequireTLSForAuth bool
	RequireAuth       bool
	// AllowInsecureAuth explicitly permits AUTH before TLS. It is unsafe and
	// disabled by default; use it only for trusted, legacy networks.
	AllowInsecureAuth bool
}

func Port25() ListenerOptions { return ListenerOptions{TLSMode: TLSStartTLS, RequireTLSForAuth: true} }
func Port465() ListenerOptions {
	return ListenerOptions{TLSMode: TLSImplicit, RequireTLS: true, RequireTLSForAuth: true, RequireAuth: true}
}
func Port587() ListenerOptions {
	return ListenerOptions{TLSMode: TLSStartTLS, RequireTLS: true, RequireTLSForAuth: true, RequireAuth: true}
}

type AuthMechanism string

const (
	AuthPlain   AuthMechanism = "PLAIN"
	AuthLogin   AuthMechanism = "LOGIN"
	AuthCRAMMD5 AuthMechanism = "CRAM-MD5"
)

type AuthRequest struct {
	Mechanism AuthMechanism
	Username  string
	Password  []byte
	Challenge []byte
	Response  string
}

// A nil error means this AUTH exchange succeeded. Identity is optional and is
// not used to decide whether the session is authenticated.
type Authenticator func(context.Context, AuthRequest) (identity string, err error)

type MailFrom struct {
	Address    string
	Parameters map[string]string
}

type Recipient struct {
	Address    string
	Parameters map[string]string
}

type Envelope struct {
	From       MailFrom
	Recipients []Recipient
}

type Session struct {
	RemoteAddr    net.Addr
	LocalAddr     net.Addr
	TLS           bool
	Authenticated bool
	Identity      string
	ClientName    string
	// MailFrom and TransactionTraceID identify the current SMTP mail transaction.
	MailFrom           string
	TransactionTraceID string
	// DataTraceID identifies the current DATA transaction for diagnostic logs.
	DataTraceID string
}

type Server struct {
	Track         func(net.Conn, context.CancelFunc) (bind func(string) bool, release func())
	Hostname      string
	TLSConfig     *tls.Config
	Authenticator Authenticator
	OnMail        func(context.Context, *Session, MailFrom) error
	// OnRcpt is required. It must reject recipients this server does not handle.
	OnRcpt func(context.Context, *Session, Recipient) error
	// OnData is required and must persist or enqueue the accepted message.
	OnData         func(context.Context, *Session, Envelope, io.Reader) error
	OnSessionError func(*Session, error)
	// OnDataReply observes the reply selected for a completed DATA transaction.
	OnDataReply     func(*Session, Envelope, SMTPError, error)
	MaxMessageBytes int64
	MaxRecipients   int
	// AuthMechanisms limits advertised and accepted AUTH mechanisms. Empty enables all supported mechanisms.
	AuthMechanisms []AuthMechanism
	CommandTimeout time.Duration
	DataTimeout    time.Duration
	MaxConnections int

	mu          sync.Mutex
	sem         chan struct{}
	listeners   map[net.Listener]struct{}
	connections map[net.Conn]context.CancelFunc
	sessions    int
	closing     bool
	drained     chan struct{}
}

func (s *Server) defaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Hostname == "" {
		s.Hostname = "localhost"
	}
	if s.MaxMessageBytes == 0 {
		s.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if s.MaxRecipients == 0 {
		s.MaxRecipients = 100
	}
	if s.CommandTimeout == 0 {
		s.CommandTimeout = 5 * time.Minute
	}
	if s.DataTimeout == 0 {
		s.DataTimeout = 10 * time.Minute
	}
	if s.MaxConnections > 0 && s.sem == nil {
		s.sem = make(chan struct{}, s.MaxConnections)
	}
	if s.listeners == nil {
		s.listeners = make(map[net.Listener]struct{})
	}
	if s.connections == nil {
		s.connections = make(map[net.Conn]context.CancelFunc)
	}
}

func (s *Server) validate(options ListenerOptions) error {
	if !validReplyText(s.Hostname) || s.MaxMessageBytes < 0 || s.MaxRecipients < 0 || s.CommandTimeout < 0 || s.DataTimeout < 0 {
		return errors.New("smtpserver: invalid server configuration")
	}
	if options.TLSMode != TLSDisabled && options.TLSMode != TLSStartTLS && options.TLSMode != TLSImplicit {
		return errors.New("smtpserver: invalid TLS mode")
	}
	if s.OnRcpt == nil {
		return errors.New("smtpserver: OnRcpt is required to prevent unintended relaying")
	}
	if s.OnData == nil {
		return errors.New("smtpserver: OnData is required to prevent accepting and discarding messages")
	}
	if (options.TLSMode == TLSImplicit || options.RequireTLS) && s.TLSConfig == nil {
		return errors.New("smtpserver: required TLS requires TLSConfig")
	}
	if options.RequireAuth && !options.AllowInsecureAuth && (options.TLSMode == TLSDisabled || s.TLSConfig == nil) {
		return errors.New("smtpserver: required AUTH needs TLS or AllowInsecureAuth")
	}
	seen := make(map[AuthMechanism]struct{}, len(s.AuthMechanisms))
	for _, mechanism := range s.AuthMechanisms {
		if mechanism != AuthPlain && mechanism != AuthLogin && mechanism != AuthCRAMMD5 {
			return fmt.Errorf("smtpserver: unsupported AUTH mechanism %q", mechanism)
		}
		if _, ok := seen[mechanism]; ok {
			return fmt.Errorf("smtpserver: duplicate AUTH mechanism %q", mechanism)
		}
		seen[mechanism] = struct{}{}
	}
	return nil
}

// Serve accepts connections until listener is closed. Closing listener stops
// new connections; Shutdown waits for current sessions to finish.
func (s *Server) Serve(listener net.Listener, options ListenerOptions) error {
	s.defaults()
	if err := s.validate(options); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = listener.Close()
		return net.ErrClosed
	}
	s.listeners[listener] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.listeners, listener); s.mu.Unlock() }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		if s.sem != nil {
			select {
			case s.sem <- struct{}{}:
			default:
				_, _ = conn.Write([]byte("421 4.3.2 Service not available\r\n"))
				_ = conn.Close()
				continue
			}
		}
		ctx, cancel, ok := s.beginSession(conn)
		if !ok {
			if s.sem != nil {
				<-s.sem
			}
			_ = conn.Close()
			continue
		}
		go func(conn net.Conn, ctx context.Context, cancel context.CancelFunc) {
			defer func() {
				if s.sem != nil {
					<-s.sem
				}
			}()
			s.handleSession(conn, options, ctx, cancel)
		}(conn, ctx, cancel)
	}
}

func (s *Server) ListenAndServe(addr string, options ListenerOptions) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("smtpserver: listen on %s: %w", addr, err)
	}
	err = s.Serve(listener, options)
	_ = listener.Close()
	return err
}

// Shutdown stops accepting new connections and waits for active sessions.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	listeners := make([]net.Listener, 0, len(s.listeners))
	for listener := range s.listeners {
		listeners = append(listeners, listener)
	}
	drained := s.drained
	if s.sessions > 0 && drained == nil {
		drained = make(chan struct{})
		s.drained = drained
	}
	s.mu.Unlock()
	for _, listener := range listeners {
		_ = listener.Close()
	}
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		_ = s.Close()
		return ctx.Err()
	}
}

// Close immediately closes active connections and cancels their callback contexts.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closing = true
	listeners := make([]net.Listener, 0, len(s.listeners))
	for listener := range s.listeners {
		listeners = append(listeners, listener)
	}
	connections := make([]net.Conn, 0, len(s.connections))
	for conn, cancel := range s.connections {
		cancel()
		connections = append(connections, conn)
	}
	if s.sessions == 0 && s.drained != nil {
		close(s.drained)
		s.drained = nil
	}
	s.mu.Unlock()
	for _, listener := range listeners {
		_ = listener.Close()
	}
	for _, conn := range connections {
		_ = conn.Close()
	}
	return nil
}

func (s *Server) beginSession(conn net.Conn) (context.Context, context.CancelFunc, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		cancel()
		return nil, nil, false
	}
	s.connections[conn] = cancel
	s.sessions++
	return ctx, cancel, true
}

func (s *Server) endSession(conn net.Conn, cancel context.CancelFunc) {
	cancel()
	s.mu.Lock()
	delete(s.connections, conn)
	s.sessions--
	if s.closing && s.sessions == 0 && s.drained != nil {
		close(s.drained)
		s.drained = nil
	}
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *Server) tlsConfig() *tls.Config {
	config := s.TLSConfig.Clone()
	if config.MinVersion == 0 {
		config.MinVersion = tls.VersionTLS12
	}
	return config
}

func (s *Server) handle(raw net.Conn, options ListenerOptions) {
	ctx, cancel, ok := s.beginSession(raw)
	if !ok {
		_ = raw.Close()
		return
	}
	s.handleSession(raw, options, ctx, cancel)
}

func (s *Server) handleSession(raw net.Conn, options ListenerOptions, ctx context.Context, cancel context.CancelFunc) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.sessionError(nil, fmt.Errorf("smtpserver: callback panic: %v", recovered))
		}
		s.endSession(raw, cancel)
	}()
	var bind func(string) bool
	if s.Track != nil {
		var release func()
		bind, release = s.Track(raw, cancel)
		defer release()
	}
	conn := raw
	tlsActive := false
	if options.TLSMode == TLSImplicit {
		tlsConn := tls.Server(raw, s.tlsConfig())
		_ = tlsConn.SetDeadline(time.Now().Add(s.CommandTimeout))
		if err := tlsConn.Handshake(); err != nil {
			s.sessionError(nil, err)
			return
		}
		conn, tlsActive = tlsConn, true
	}
	session := &Session{RemoteAddr: raw.RemoteAddr(), LocalAddr: raw.LocalAddr(), TLS: tlsActive}
	br, bw := bufio.NewReader(conn), bufio.NewWriter(conn)
	if err := writeReply(bw, SMTPError{Code: 220, Message: s.Hostname + " ESMTP ready"}); err != nil {
		return
	}

	var greeted, ehlo bool
	var from *MailFrom
	var recipients []Recipient
	reset := func() {
		from = nil
		recipients = nil
		session.MailFrom = ""
		session.TransactionTraceID = ""
	}
	for {
		_ = conn.SetDeadline(time.Now().Add(s.CommandTimeout))
		line, err := readLine(br, 512)
		if err != nil {
			if errors.Is(err, errLineTooLong) {
				_ = writeReply(bw, SMTPError{Code: 500, Enhanced: "5.5.2", Message: "Command line too long"})
			}
			s.sessionError(session, err)
			return
		}
		if !validCommandLine(line) {
			_ = writeReply(bw, SMTPError{Code: 500, Enhanced: "5.5.2", Message: "Invalid command characters"})
			continue
		}
		if ctx.Err() != nil {
			return
		}
		verb, arg := splitCommand(line)
		switch verb {
		case "EHLO", "HELO":
			if arg == "" || strings.Contains(arg, " ") || validateDomain(arg) != nil {
				_ = writeReply(bw, SMTPError{Code: 501, Enhanced: "5.5.4", Message: "Missing domain"})
				continue
			}
			greeted, ehlo, session.ClientName = true, verb == "EHLO", arg
			reset()
			if ehlo {
				_ = s.writeEHLO(bw, options, tlsActive)
			} else {
				_ = writeReply(bw, SMTPError{Code: 250, Message: s.Hostname})
			}
		case "NOOP":
			_ = writeReply(bw, SMTPError{Code: 250, Message: "OK"})
		case "RSET":
			if arg != "" {
				_ = writeReply(bw, SMTPError{Code: 501, Enhanced: "5.5.4", Message: "RSET does not accept parameters"})
				continue
			}
			reset()
			_ = writeReply(bw, SMTPError{Code: 250, Message: "OK"})
		case "QUIT":
			if arg != "" {
				_ = writeReply(bw, SMTPError{Code: 501, Enhanced: "5.5.4", Message: "QUIT does not accept parameters"})
				continue
			}
			_ = writeReply(bw, SMTPError{Code: 221, Message: s.Hostname + " closing connection"})
			return
		case "STARTTLS":
			if arg != "" {
				_ = writeReply(bw, SMTPError{Code: 501, Enhanced: "5.5.4", Message: "STARTTLS does not accept parameters"})
				continue
			}
			if !ehlo || from != nil {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "Send EHLO before STARTTLS"})
				continue
			}
			if options.TLSMode != TLSStartTLS || tlsActive {
				_ = writeReply(bw, SMTPError{Code: 502, Enhanced: "5.5.1", Message: "Command not implemented"})
				continue
			}
			if s.TLSConfig == nil {
				_ = writeReply(bw, SMTPError{Code: 454, Enhanced: "4.7.0", Message: "TLS not available"})
				continue
			}
			if err := writeReply(bw, SMTPError{Code: 220, Enhanced: "2.0.0", Message: "Ready to start TLS"}); err != nil {
				return
			}
			tlsConn := tls.Server(conn, s.tlsConfig())
			_ = tlsConn.SetDeadline(time.Now().Add(s.CommandTimeout))
			if err := tlsConn.Handshake(); err != nil {
				s.sessionError(session, err)
				return
			}
			conn, br, bw, tlsActive = tlsConn, bufio.NewReader(tlsConn), bufio.NewWriter(tlsConn), true
			session.TLS, session.Authenticated, session.Identity, greeted, ehlo = true, false, "", false, false
			reset()
		case "AUTH":
			if session.Authenticated {
				_ = writeReply(bw, SMTPError{Code: 503, Message: "Already authenticated"})
				continue
			}
			if !ehlo {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "Send EHLO first"})
				continue
			}
			if from != nil {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "AUTH not permitted during a mail transaction"})
				continue
			}
			if !tlsActive && !options.AllowInsecureAuth {
				_ = writeReply(bw, SMTPError{Code: 538, Enhanced: "5.7.11", Message: "Encryption required for requested authentication mechanism"})
				continue
			}
			if s.Authenticator == nil {
				_ = writeReply(bw, SMTPError{Code: 502, Enhanced: "5.5.1", Message: "AUTH not supported"})
				continue
			}
			authCtx, authCancel := context.WithTimeout(ctx, s.CommandTimeout)
			identity, authErr := s.authenticate(authCtx, br, bw, arg)
			authCancel()
			if authErr != nil {
				_ = writeReply(bw, replyForError(authErr))
				continue
			}
			if bind != nil && !bind(identity) {
				return
			}
			session.Authenticated, session.Identity = true, identity
			_ = writeReply(bw, SMTPError{Code: 235, Enhanced: "2.7.0", Message: "Authentication successful"})
		case "MAIL":
			if !greeted {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "Send HELO/EHLO first"})
				continue
			}
			if options.RequireTLS && !tlsActive {
				_ = writeReply(bw, SMTPError{Code: 530, Enhanced: "5.7.0", Message: "Must issue STARTTLS first"})
				continue
			}
			if options.RequireAuth && !session.Authenticated {
				_ = writeReply(bw, SMTPError{Code: 530, Enhanced: "5.7.0", Message: "Authentication required"})
				continue
			}
			mailFrom, err := parsePath(arg, "FROM:", true)
			if err != nil {
				_ = writeReply(bw, pathErrorReply(err, "MAIL FROM"))
				continue
			}
			candidate := MailFrom{Address: mailFrom, Parameters: map[string]string{}}
			if s.OnMail != nil {
				callCtx, callCancel := context.WithTimeout(ctx, s.CommandTimeout)
				err = safeCallback(func() error { return s.OnMail(callCtx, session, cloneMailFrom(candidate)) })
				callCancel()
			}
			if err != nil {
				_ = writeReply(bw, replyForError(err))
				continue
			}
			from, recipients = &candidate, nil
			session.MailFrom = candidate.Address
			traceBytes := make([]byte, 16)
			if _, err := rand.Read(traceBytes); err == nil {
				session.TransactionTraceID = hex.EncodeToString(traceBytes)
			}
			_ = writeReply(bw, SMTPError{Code: 250, Enhanced: "2.1.0", Message: "OK"})
		case "RCPT":
			if from == nil {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "Need MAIL FROM first"})
				continue
			}
			if s.MaxRecipients > 0 && len(recipients) >= s.MaxRecipients {
				_ = writeReply(bw, SMTPError{Code: 452, Enhanced: "4.5.3", Message: "Too many recipients"})
				continue
			}
			address, err := parsePath(arg, "TO:", false)
			if err != nil {
				_ = writeReply(bw, pathErrorReply(err, "RCPT TO"))
				continue
			}
			recipient := Recipient{Address: address, Parameters: map[string]string{}}
			callCtx, callCancel := context.WithTimeout(ctx, s.CommandTimeout)
			err = safeCallback(func() error { return s.OnRcpt(callCtx, session, cloneRecipient(recipient)) })
			callCancel()
			if err != nil {
				_ = writeReply(bw, replyForError(err))
				continue
			}
			recipients = append(recipients, recipient)
			_ = writeReply(bw, SMTPError{Code: 250, Enhanced: "2.1.5", Message: "OK"})
		case "DATA":
			if from == nil || len(recipients) == 0 {
				_ = writeReply(bw, SMTPError{Code: 503, Enhanced: "5.5.1", Message: "Need MAIL FROM and RCPT TO first"})
				continue
			}
			if arg != "" {
				_ = writeReply(bw, SMTPError{Code: 501, Enhanced: "5.5.4", Message: "DATA does not accept parameters"})
				continue
			}
			if err := writeReply(bw, SMTPError{Code: 354, Message: "End data with <CR><LF>.<CR><LF>"}); err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(s.DataTimeout))
			data := &dataReader{reader: br, max: s.MaxMessageBytes}
			env := cloneEnvelope(Envelope{From: *from, Recipients: recipients})
			traceBytes := make([]byte, 16)
			if _, err := rand.Read(traceBytes); err == nil {
				session.DataTraceID = hex.EncodeToString(traceBytes)
			} else {
				session.DataTraceID = ""
			}
			dataCtx, dataCancel := context.WithTimeout(ctx, s.DataTimeout)
			dataErr := safeCallback(func() error { return s.OnData(dataCtx, session, env, data) })
			dataCancel()
			callbackReadAll := data.done
			if _, err := io.Copy(io.Discard, data); err != nil && dataErr == nil {
				dataErr = err
			}
			if data.fatal {
				reply := replyForError(dataErr)
				writeErr := writeReply(bw, reply)
				s.notifyDataReply(session, env, reply, writeErr)
				s.sessionError(session, dataErr)
				return
			}
			if !data.done {
				drainData(br)
			}
			if dataErr == nil && !callbackReadAll {
				dataErr = errors.New("smtpserver: OnData returned before reading the complete message")
			}
			reply := SMTPError{Code: 250, Enhanced: "2.0.0", Message: "Message accepted for delivery"}
			if dataErr != nil {
				reply = replyForError(dataErr)
			}
			writeErr := writeReply(bw, reply)
			s.notifyDataReply(session, env, reply, writeErr)
			reset()
		default:
			_ = writeReply(bw, SMTPError{Code: 500, Enhanced: "5.5.2", Message: "Command unrecognized"})
		}
	}
}

func (s *Server) sessionError(session *Session, err error) {
	if err != nil && s.OnSessionError != nil {
		defer func() { _ = recover() }()
		s.OnSessionError(session, err)
	}
}

func (s *Server) notifyDataReply(session *Session, env Envelope, reply SMTPError, writeErr error) {
	if s.OnDataReply == nil {
		return
	}
	defer func() { _ = recover() }()
	s.OnDataReply(session, env, reply, writeErr)
}

func safeCallback(callback func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("smtpserver: callback panic: %v", recovered)
		}
	}()
	return callback()
}

func safeAuth(callback func() (string, error)) (identity string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("smtpserver: callback panic: %v", recovered)
		}
	}()
	return callback()
}

func (s *Server) writeEHLO(w *bufio.Writer, options ListenerOptions, tlsActive bool) error {
	lines := []string{s.Hostname}
	if options.TLSMode == TLSStartTLS && !tlsActive && s.TLSConfig != nil {
		lines = append(lines, "STARTTLS")
	}
	if s.Authenticator != nil && (tlsActive || options.AllowInsecureAuth) {
		mechanisms := s.authMechanisms()
		values := make([]string, len(mechanisms))
		for i, mechanism := range mechanisms {
			values[i] = string(mechanism)
		}
		lines = append(lines, "AUTH "+strings.Join(values, " "))
	}
	for i, line := range lines {
		sep := "-"
		if i == len(lines)-1 {
			sep = " "
		}
		if _, err := fmt.Fprintf(w, "250%s%s\r\n", sep, line); err != nil {
			return err
		}
	}
	return w.Flush()
}

var errAuthCancelled = &SMTPError{Code: 501, Enhanced: "5.7.0", Message: "Authentication canceled"}
var errLineTooLong = errors.New("SMTP line too long")
var errUnsupportedParameter = errors.New("unsupported ESMTP parameter")

func (s *Server) authenticate(ctx context.Context, br *bufio.Reader, bw *bufio.Writer, arg string) (string, error) {
	parts := strings.Fields(arg)
	if len(parts) == 0 {
		return "", &SMTPError{Code: 501, Enhanced: "5.5.4", Message: "Missing AUTH mechanism"}
	}
	mechanism, initial := AuthMechanism(strings.ToUpper(parts[0])), ""
	if !s.authEnabled(mechanism) {
		return "", &SMTPError{Code: 504, Enhanced: "5.5.4", Message: "Unsupported authentication mechanism"}
	}
	if len(parts) > 1 {
		initial = parts[1]
	}
	if len(parts) > 2 {
		return "", &SMTPError{Code: 501, Enhanced: "5.5.4", Message: "Invalid AUTH command"}
	}
	readResponse := func() (string, error) {
		value, err := readLine(br, 512)
		if err != nil {
			return "", err
		}
		if value == "*" {
			return "", errAuthCancelled
		}
		return value, nil
	}
	decode := func(value string) ([]byte, error) {
		if value == "=" {
			return nil, nil
		}
		return base64.StdEncoding.DecodeString(value)
	}
	request := AuthRequest{Mechanism: mechanism}
	switch mechanism {
	case AuthPlain:
		if initial == "" {
			if err := writeChallenge(bw, ""); err != nil {
				return "", err
			}
			var err error
			initial, err = readResponse()
			if err != nil {
				return "", err
			}
		}
		decoded, err := decode(initial)
		if err != nil {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid base64 data"}
		}
		fields := strings.Split(string(decoded), "\x00")
		if len(fields) != 3 {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid PLAIN response"}
		}
		request.Username, request.Password = fields[1], []byte(fields[2])
	case AuthLogin:
		if initial == "" {
			if err := writeChallenge(bw, "Username:"); err != nil {
				return "", err
			}
			var err error
			initial, err = readResponse()
			if err != nil {
				return "", err
			}
		}
		user, err := decode(initial)
		if err != nil {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid base64 data"}
		}
		if err := writeChallenge(bw, "Password:"); err != nil {
			return "", err
		}
		passwordLine, err := readResponse()
		if err != nil {
			return "", err
		}
		password, err := decode(passwordLine)
		if err != nil {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid base64 data"}
		}
		request.Username, request.Password = string(user), password
	case AuthCRAMMD5:
		if initial != "" {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.4", Message: "CRAM-MD5 does not accept an initial response"}
		}
		challenge := make([]byte, 24)
		if _, err := rand.Read(challenge); err != nil {
			return "", err
		}
		request.Challenge = challenge
		if err := writeChallenge(bw, string(challenge)); err != nil {
			return "", err
		}
		responseLine, err := readResponse()
		if err != nil {
			return "", err
		}
		decoded, err := decode(responseLine)
		if err != nil {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid base64 data"}
		}
		fields := strings.Fields(string(decoded))
		if len(fields) != 2 {
			return "", &SMTPError{Code: 501, Enhanced: "5.5.2", Message: "Invalid CRAM-MD5 response"}
		}
		request.Username, request.Response = fields[0], fields[1]
	default:
		return "", &SMTPError{Code: 504, Enhanced: "5.5.4", Message: "Unsupported authentication mechanism"}
	}
	return safeAuth(func() (string, error) { return s.Authenticator(ctx, request) })
}

func (s *Server) authMechanisms() []AuthMechanism {
	if len(s.AuthMechanisms) == 0 {
		return []AuthMechanism{AuthPlain, AuthLogin, AuthCRAMMD5}
	}
	return append([]AuthMechanism(nil), s.AuthMechanisms...)
}
func (s *Server) authEnabled(target AuthMechanism) bool {
	for _, mechanism := range s.authMechanisms() {
		if mechanism == target {
			return true
		}
	}
	return false
}

func writeChallenge(w *bufio.Writer, value string) error {
	_, err := fmt.Fprintf(w, "334 %s\r\n", base64.StdEncoding.EncodeToString([]byte(value)))
	if err != nil {
		return err
	}
	return w.Flush()
}
func writeReply(w *bufio.Writer, reply SMTPError) error {
	if reply.Code < 100 || reply.Code > 599 || !validReplyText(reply.Message) || (reply.Enhanced != "" && !validEnhancedCode(reply.Enhanced)) {
		return errors.New("smtpserver: unsafe SMTP reply")
	}
	if reply.Enhanced != "" {
		if _, err := fmt.Fprintf(w, "%d %s %s\r\n", reply.Code, reply.Enhanced, reply.Message); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "%d %s\r\n", reply.Code, reply.Message); err != nil {
			return err
		}
	}
	return w.Flush()
}

func readLine(br *bufio.Reader, limit int) (string, error) {
	line := make([]byte, 0, limit)
	for len(line) < limit {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		line = append(line, b)
		if b == '\n' {
			if len(line) < 2 || line[len(line)-2] != '\r' {
				return "", errors.New("SMTP lines must end in CRLF")
			}
			return string(line[:len(line)-2]), nil
		}
	}
	return "", errLineTooLong
}
func splitCommand(line string) (string, string) {
	if line == "" {
		return "", ""
	}
	verb, arg, found := strings.Cut(line, " ")
	if !found {
		return strings.ToUpper(verb), ""
	}
	return strings.ToUpper(verb), strings.TrimLeft(arg, " ")
}

func validCommandLine(line string) bool {
	for _, b := range []byte(line) {
		if b < 32 || b > 126 {
			return false
		}
	}
	return true
}

func pathErrorReply(err error, command string) SMTPError {
	if errors.Is(err, errUnsupportedParameter) {
		return SMTPError{Code: 555, Enhanced: "5.5.4", Message: "Unsupported parameter"}
	}
	return SMTPError{Code: 501, Enhanced: "5.5.4", Message: "Malformed " + command}
}
func parsePath(arg, prefix string, allowNull bool) (string, error) {
	if !strings.HasPrefix(strings.ToUpper(arg), prefix) {
		return "", errors.New("missing path prefix")
	}
	value := strings.TrimSpace(arg[len(prefix):])
	if !strings.HasPrefix(value, "<") {
		return "", errors.New("missing angle bracket")
	}
	end, err := pathEnd(value)
	if err != nil {
		return "", errors.New("invalid path")
	}
	if strings.TrimSpace(value[end+1:]) != "" {
		return "", errUnsupportedParameter
	}
	address := value[1:end]
	if address == "" {
		if allowNull {
			return "", nil
		}
		return "", errors.New("empty recipient")
	}
	if err := validateMailbox(address, !allowNull); err != nil {
		return "", err
	}
	return address, nil
}

func pathEnd(value string) (int, error) {
	quoted, escaped := false, false
	for i := 1; i < len(value); i++ {
		c := value[i]
		if escaped {
			escaped = false
			continue
		}
		if quoted && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if !quoted && c == '>' {
			return i, nil
		}
		if !quoted && c == '<' {
			return 0, errors.New("nested path")
		}
	}
	return 0, errors.New("unterminated path")
}
func validateMailbox(address string, allowPostmaster bool) error {
	if len(address) > 254 {
		return errors.New("mailbox too long")
	}
	for _, b := range []byte(address) {
		if b > 127 || b <= 32 || b == 127 {
			return errors.New("non-ASCII or control address")
		}
	}
	if allowPostmaster && strings.EqualFold(address, "postmaster") {
		return nil
	}
	at, quoted, escaped := -1, false, false
	for i := 0; i < len(address); i++ {
		c := address[i]
		if escaped {
			escaped = false
			continue
		}
		if quoted && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if !quoted && c == '@' {
			if at >= 0 {
				return errors.New("multiple at signs")
			}
			at = i
		}
	}
	if quoted || escaped || at <= 0 || at == len(address)-1 {
		return errors.New("invalid mailbox")
	}
	if err := validateLocal(address[:at]); err != nil {
		return err
	}
	return validateDomain(address[at+1:])
}
func validateLocal(value string) error {
	if len(value) > 64 {
		return errors.New("local part too long")
	}
	if strings.HasPrefix(value, "\"") {
		if len(value) < 2 || !strings.HasSuffix(value, "\"") {
			return errors.New("invalid quoted local part")
		}
		for i := 1; i < len(value)-1; i++ {
			c := value[i]
			if c == '\\' {
				i++
				if i >= len(value)-1 || value[i] < 33 || value[i] > 126 {
					return errors.New("invalid quoted local part")
				}
				continue
			}
			if c == '"' || c < 33 || c > 126 {
				return errors.New("invalid quoted local part")
			}
		}
		return nil
	}
	allowed := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", rune(c))
	}
	if strings.HasPrefix(value, ".") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") {
		return errors.New("invalid dot atom")
	}
	for i := 0; i < len(value); i++ {
		if value[i] != '.' && !allowed(value[i]) {
			return errors.New("invalid local part")
		}
	}
	return nil
}
func validateDomain(value string) error {
	if len(value) > 255 {
		return errors.New("domain too long")
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		literal := value[1 : len(value)-1]
		if strings.HasPrefix(literal, "IPv6:") {
			address, err := netip.ParseAddr(literal[len("IPv6:"):])
			if err == nil && address.Is6() {
				return nil
			}
			return errors.New("invalid IPv6 address literal")
		}
		address, err := netip.ParseAddr(literal)
		if err != nil || !address.Is4() {
			return errors.New("invalid address literal")
		}
		return nil
	}
	if strings.HasPrefix(value, ".") || strings.HasSuffix(value, ".") || strings.Contains(value, "..") {
		return errors.New("invalid domain")
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("invalid domain label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return errors.New("invalid domain")
			}
		}
	}
	return nil
}

func cloneMailFrom(value MailFrom) MailFrom {
	return MailFrom{Address: value.Address, Parameters: cloneParameters(value.Parameters)}
}

func cloneRecipient(value Recipient) Recipient {
	return Recipient{Address: value.Address, Parameters: cloneParameters(value.Parameters)}
}

func cloneEnvelope(value Envelope) Envelope {
	result := Envelope{From: cloneMailFrom(value.From), Recipients: make([]Recipient, len(value.Recipients))}
	for i, recipient := range value.Recipients {
		result.Recipients[i] = cloneRecipient(recipient)
	}
	return result
}

func cloneParameters(value map[string]string) map[string]string {
	result := make(map[string]string, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

type dataReader struct {
	reader      *bufio.Reader
	max, read   int64
	pending     []byte
	done, fatal bool
}

func (r *dataReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 && !r.done {
		line, err := readLine(r.reader, 1000)
		if err != nil {
			r.fatal = true
			return 0, err
		}
		if line == "." {
			r.done = true
			break
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		line += "\r\n"
		r.read += int64(len(line))
		if r.max > 0 && r.read > r.max {
			return 0, &SMTPError{Code: 552, Enhanced: "5.3.4", Message: "Message size exceeds fixed maximum message size"}
		}
		r.pending = []byte(line)
	}
	if len(r.pending) == 0 && r.done {
		return 0, io.EOF
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
func drainData(br *bufio.Reader) {
	for {
		line, err := readLine(br, 1000)
		if err != nil || line == "." {
			return
		}
	}
}
