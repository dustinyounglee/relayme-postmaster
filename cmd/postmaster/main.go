package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dustinyounglee/relayme-postmaster/internal/admin"
	"github.com/dustinyounglee/relayme-postmaster/internal/backup"
	"github.com/dustinyounglee/relayme-postmaster/internal/engine"
	"github.com/dustinyounglee/relayme-postmaster/internal/gateway"
	"github.com/dustinyounglee/relayme-postmaster/internal/server"
)

const usage = `postmaster-v2 serve | setup-code | admin-reset (password from stdin) | admin-init | register | backup FILE | restore FILE | mailbox-set user@example.com (password from stdin)`

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "--help" {
		fmt.Println(usage)
		return nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	dir, err := filepath.Abs(env("PM_DATA", "./data"))
	if err != nil {
		return err
	}
	if args[0] == "restore" {
		if len(args) != 2 {
			return errors.New(usage)
		}
		return backup.Restore(args[1], dir)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if args[0] == "setup-code" && len(args) == 1 {
		if _, err := os.Stat(filepath.Join(dir, "administrator.json")); !os.IsNotExist(err) {
			return errors.New("setup is no longer available")
		}
		b, err := os.ReadFile(filepath.Join(dir, "admin.token"))
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("exclusive data lock (stop the service first): %w", err)
	}
	host := env("PM_HOSTNAME", "mail.example.test")
	switch {
	case args[0] == "backup" && len(args) == 2:
		return backup.Create(dir, args[1])
	case args[0] == "admin-reset" && len(args) == 1:
		scan := bufio.NewScanner(os.Stdin)
		if !scan.Scan() {
			return errors.New("expected new administrator password on stdin")
		}
		return admin.Reset(dir, scan.Text())
	case args[0] == "admin-init" && len(args) == 1:
		return admin.InitToken(dir)
	case args[0] == "register" && len(args) == 1:
		return gateway.Register(ctx, dir)
	case args[0] == "mailbox-set" && len(args) == 2:
		if strings.TrimSpace(args[1]) == "" {
			return errors.New(usage)
		}
		scan := bufio.NewScanner(os.Stdin)
		if !scan.Scan() {
			return errors.New("expected password on stdin")
		}
		e, err := engine.Open(ctx, dir, host, args[1], scan.Text())
		if err != nil {
			return err
		}
		e.Close()
		log.Println("mailbox saved")
		return nil
	case args[0] == "serve" && len(args) == 1:
	default:
		return errors.New(usage)
	}
	// The exclusive lock guarantees no other process owns these interrupted spools.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && (strings.HasPrefix(name, ".delivery-") || strings.HasPrefix(name, ".submit-")) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	s := server.Server{Dir: dir, Hostname: host, IMAPS: env("PM_IMAPS", ":993"), SMTPS: env("PM_SMTPS", ":465"), Submission: env("PM_SUBMISSION", ":587"), LMTP: env("PM_LMTP", "127.0.0.1:10024")}
	switch env("PM_MODE", "direct") {
	case "tunnel":
		s.Tunnel = true
	case "direct":
	default:
		return errors.New("PM_MODE must be direct or tunnel")
	}
	if ip := os.Getenv("PM_GATEWAY_IP"); ip != "" {
		s.AllowedGateway, err = netip.ParseAddr(ip)
		if err != nil {
			return err
		}
	}
	s.AdminAddr = os.Getenv("PM_ADMIN_ADDR")
	if s.AdminAddr != "" {
		if _, err = os.Stat(filepath.Join(dir, "postmaster.db")); os.IsNotExist(err) {
			if err = admin.BootstrapTLS(dir, host); err != nil {
				return err
			}
		}
	}
	s.TLS, err = server.LoadTLS(filepath.Join(dir, "tls/fullchain.pem"), filepath.Join(dir, "tls/privkey.pem"))
	if err != nil {
		return err
	}
	s.DeliveryTLS = s.TLS
	if _, err = os.Stat(filepath.Join(dir, "lmtp-tls")); err == nil {
		s.DeliveryTLS, err = server.LoadTLS(filepath.Join(dir, "lmtp-tls/fullchain.pem"), filepath.Join(dir, "lmtp-tls/privkey.pem"))
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	err = s.ConfigureOutbound(os.Getenv("PM_OUTBOUND"), os.Getenv("PM_SMTP_CONFIG"))
	if err != nil {
		return err
	}
	s.Gateway, err = gateway.Open(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || s.Tunnel {
			return err
		}
		if s.OutboundMode() == "none" {
			log.Print("no Gateway identity: SMTP submission will return 451")
		}
	}
	e, err := engine.Open(ctx, dir, host, "", "")
	if err != nil && (!errors.Is(err, engine.ErrEmpty) || s.AdminAddr == "") {
		return err
	}
	defer func() {
		if e != nil {
			e.Close()
		}
	}()
	var setup func(string, string) error
	var ready chan server.Mailbox
	if e == nil {
		ready = make(chan server.Mailbox, 1)
		s.Ready = ready
		setup = func(address, pass string) error {
			first, err := engine.Open(ctx, dir, host, address, pass)
			if err != nil {
				return err
			}
			e = first
			e.StartAuthCache()
			return nil
		}
	} else {
		s.Mail = e
	}
	if s.AdminAddr != "" {
		s.Admin, err = admin.Handler(dir, func() admin.Directory { return e }, setup, func() {
			if ready != nil {
				ready <- e
			}
		}, &s)
		if err != nil {
			return err
		}
	}
	return s.Run(ctx)
}
