package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyImportAtomicAndOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "mailboxes.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(legacy, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`["old@example.test","invalid"]`)
	if db, _, err := openDirectory(dir); err == nil {
		db.Close()
		t.Fatal("invalid import accepted")
	}
	write(`["Sales@example.test","sales@example.test"]`)
	db, rows, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != (Mailbox{Address: "sales@example.test", Enabled: true}) {
		t.Fatal(rows)
	}
	if _, err = db.Exec(`UPDATE mailboxes SET enabled=0,quota_bytes=512`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	write(`["sales@example.test","other@example.test"]`)
	db, rows, err = openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if len(rows) != 1 || rows[0] != (Mailbox{Address: "sales@example.test", QuotaBytes: 512}) {
		t.Fatal(rows)
	}
}
