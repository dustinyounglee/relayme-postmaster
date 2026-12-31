package engine

import (
	"database/sql"
	"errors"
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

func TestUpgradeOrganization(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "postmaster.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE mailboxes(id INTEGER PRIMARY KEY,address TEXT NOT NULL UNIQUE,enabled INTEGER,quota_bytes INTEGER);
 INSERT INTO mailboxes VALUES(7,'legacy@example.test',0,99);PRAGMA user_version=1;`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, list, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if len(list) != 1 || list[0] != (Mailbox{Address: "legacy@example.test", QuotaBytes: 99}) {
		t.Fatal(list)
	}
	e := Engine{db: db}
	o, err := e.Organization(0)
	if err != nil || len(o.Boxes) != 1 || o.Boxes[0].Owner != 0 || o.Boxes[0].Readable {
		t.Fatal(o, err)
	}
	if err = e.ChangeOrganization(0, OrgChange{Action: "department", Name: "Invalid", Department: 99}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err = e.Organization(99); !errors.Is(err, ErrExpired) {
		t.Fatal(err)
	}
}

func TestAliasReservationAndAuditRollback(t *testing.T) {
	dir := t.TempDir()
	db, _, err := openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	const first = "first@example.test"
	const second = "second@example.test"
	const alias = "team@example.test"
	if _, err = db.Exec(`INSERT INTO mailboxes(address,enabled,quota_bytes) VALUES(?,1,0),(?,1,0)`, first, second); err != nil {
		t.Fatal(err)
	}
	e := Engine{db: db, users: map[string]bool{first: true, second: true}, changed: make(chan struct{}, 1)}
	if err = e.loadAliases(); err != nil {
		t.Fatal(err)
	}
	if err = e.SetAlias(first, alias, true); err != nil || e.Recipient(alias) != first || e.Has(alias) {
		t.Fatal(err)
	}
	if got := e.Addresses(); len(got) != 1 || got[0] != alias {
		t.Fatal(got)
	}
	if _, err = db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON mailbox_audit BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err = e.SetAlias(first, alias, false); err == nil || e.Recipient(alias) != first {
		t.Fatal("audit failure must roll back")
	}
	if _, err = db.Exec(`DROP TRIGGER reject_audit`); err != nil {
		t.Fatal(err)
	}
	if err = e.SetAlias(first, alias, false); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, _, err = openDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e.db = db
	if err = e.loadAliases(); err != nil || e.Recipient(alias) != "" {
		t.Fatal(err)
	}
	if err = e.SetAlias(second, alias, true); !errors.Is(err, ErrConflict) {
		t.Fatal("retired alias reassigned", err)
	}
	if _, err = e.Create(alias, "fixture-secret", 0); !errors.Is(err, ErrConflict) {
		t.Fatal("retired alias reused", err)
	}
	if err = e.SetAlias(first, alias, true); err != nil {
		t.Fatal(err)
	}
}
