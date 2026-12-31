package server

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRelayConfig(t *testing.T) {
	data := t.TempDir()
	file := filepath.Join(t.TempDir(), "relay.json")
	const cfg = `{"Host":"smtp.example.test","Port":587,"TLS":"starttls","Username":"provider","Password":"test-only","Senders":["Sales@example.test"]}`
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(file, cfg)
	for _, mode := range []string{"", "gateway"} {
		if r, err := LoadSMTPRelay(mode, "", data); err != nil || r != nil {
			t.Fatal(mode, err)
		}
		if _, err := LoadSMTPRelay(mode, file, data); err == nil {
			t.Fatal("implicit switch")
		}
	}
	if r, err := LoadSMTPRelay("smtp", file, data); err != nil || !r.senders[address] || r.tls.InsecureSkipVerify || r.tls.ServerName != "smtp.example.test" {
		t.Fatal("relay config", err)
	}
	for _, bad := range []string{strings.Replace(cfg, "starttls", "none", 1), strings.Replace(cfg, "test-only", "", 1), strings.Replace(cfg, "Sales@example.test", "*", 1), cfg + cfg, strings.Replace(cfg, "587", "0", 1)} {
		write(file, bad)
		if _, err := LoadSMTPRelay("smtp", file, data); err == nil || strings.Contains(err.Error(), "test-only") {
			t.Fatal("configuration did not fail safely")
		}
	}
	inside := filepath.Join(data, "relay.json")
	write(inside, cfg)
	if _, err := LoadSMTPRelay("smtp", inside, data); err == nil {
		t.Fatal("secret included in data volume")
	}
	if runtime.GOOS != "windows" {
		write(file, cfg)
		if err := os.Chmod(file, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSMTPRelay("smtp", file, data); err == nil {
			t.Fatal("world-readable password")
		}
	}
}

func TestRelayDisabledByDefault(t *testing.T) {
	if _, err := LoadSMTPRelay("smtp", "", t.TempDir()); err == nil {
		t.Fatal("missing credentials")
	}
	if _, err := LoadSMTPRelay("auto", "", t.TempDir()); err == nil {
		t.Fatal("unexpected fallback mode")
	}
	if !errors.Is(relayReply(errors.New("private upstream text")), relayUnavailable) {
		t.Fatal("unsafe transport error")
	}
}
