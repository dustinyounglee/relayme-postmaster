package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Mailbox is RelayMe policy only. Passwords and message data belong to Mox.
type Mailbox struct {
	Address    string `json:"address"`
	Enabled    bool   `json:"enabled"`
	QuotaBytes int64  `json:"quota_bytes"`
}

func openDirectory(dir string) (*sql.DB, []Mailbox, error) {
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "postmaster.db")}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	list, err := loadDirectory(db, dir)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, list, nil
}

func loadDirectory(db *sql.DB, dir string) ([]Mailbox, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return nil, err
	}
	switch version {
	case 0:
		if _, err = tx.Exec(`CREATE TABLE mailboxes (
 id INTEGER PRIMARY KEY, address TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 quota_bytes INTEGER NOT NULL CHECK(quota_bytes>=0)
 ); PRAGMA user_version=1;`); err != nil {
			return nil, err
		}
		// Import exactly once. Leaving the original file in place must not cause
		// previously disabled mailboxes to be re-enabled on subsequent restarts.
		b, err := os.ReadFile(filepath.Join(dir, "mailboxes.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			var legacy []string
			if err = json.Unmarshal(b, &legacy); err != nil {
				return nil, err
			}
			for _, addr := range legacy {
				addr = strings.ToLower(addr)
				if !valid(addr) {
					return nil, ErrInvalid
				}
				if _, err = tx.Exec(`INSERT INTO mailboxes(address,enabled,quota_bytes) VALUES(?,1,0) ON CONFLICT(address) DO NOTHING`, addr); err != nil {
					return nil, err
				}
			}
		}
		fallthrough
	case 1:
		if _, err = tx.Exec(orgSchema); err != nil {
			return nil, err
		}
		fallthrough
	case 2:
		if _, err = tx.Exec(managementSchema); err != nil {
			return nil, err
		}
	case 3:
	default:
		return nil, fmt.Errorf("unsupported mailbox schema %d", version)
	}
	rows, err := tx.Query("SELECT address,enabled,quota_bytes FROM mailboxes ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Mailbox
	for rows.Next() {
		var m Mailbox
		if err = rows.Scan(&m.Address, &m.Enabled, &m.QuotaBytes); err != nil {
			return nil, err
		}
		if !valid(m.Address) {
			return nil, ErrInvalid
		}
		list = append(list, m)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return list, tx.Commit()
}
