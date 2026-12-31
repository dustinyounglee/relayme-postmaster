package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
)

func TestQueueOverview(t *testing.T) {
	a := testAdapter(t)
	dir := t.TempDir()
	s, err := a.snapshot("pull")
	if err != nil || s.Pending != 0 || len(s.Recent) != 0 {
		t.Fatal(s, err)
	}
	for _, state := range []string{"done", "pending", "quarantine"} {
		if _, err = a.Exec(`INSERT INTO jobs(domain,id,sender,recipient,state,created,attempts) VALUES('private.test',?,'secret@example.test','blind@private.test',?,?,2)`, state, state, epoch); err != nil {
			t.Fatal(err)
		}
	}
	s, err = a.snapshot("https")
	if err != nil || s.Pending != 1 || s.Quarantine != 1 || s.Oldest != epoch || len(s.Recent) != 3 || s.Recent[0].State != "quarantine" {
		t.Fatal(s, err)
	}
	if err = s.Publish(dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ingress-status.json"))
	if err != nil || bytes.Contains(data, []byte(".test")) {
		t.Fatal("sensitive snapshot", err)
	}
	if state, q := overview.Read(dir, time.Unix(s.At, 0)); state != "current" || q.Mode != "https" {
		t.Fatal(state, q)
	}
	if state, q := overview.Read(dir, time.Unix(s.At+46, 0)); state != "stale" || q != nil {
		t.Fatal(state, q)
	}
}
