package engine

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/mjl-/mox/store"
)

// Keep retired addresses reserved. A delayed message must never reach another
// owner simply because an alias was removed and reassigned during a retry.
const managementSchema = `
CREATE TABLE aliases(address TEXT PRIMARY KEY, target TEXT NOT NULL REFERENCES mailboxes(address),active INTEGER NOT NULL CHECK(active IN (0,1)));
CREATE TABLE mailbox_audit(id INTEGER PRIMARY KEY, at INTEGER NOT NULL DEFAULT(unixepoch()),action TEXT NOT NULL,address TEXT NOT NULL,detail TEXT NOT NULL DEFAULT '');
CREATE TRIGGER audit_create AFTER INSERT ON mailboxes BEGIN
 INSERT INTO mailbox_audit(action,address,detail) VALUES('create',NEW.address,NEW.quota_bytes);
END;
CREATE TRIGGER audit_enable AFTER UPDATE OF enabled ON mailboxes WHEN OLD.enabled<>NEW.enabled BEGIN
 INSERT INTO mailbox_audit(action,address) VALUES(CASE NEW.enabled WHEN 1 THEN 'enable' ELSE 'disable' END,NEW.address);
END;
CREATE TRIGGER audit_quota AFTER UPDATE OF quota_bytes ON mailboxes WHEN OLD.quota_bytes<>NEW.quota_bytes BEGIN
 INSERT INTO mailbox_audit(action,address,detail) VALUES('quota',NEW.address,NEW.quota_bytes);
END;
PRAGMA user_version=3;`

type aliasRecord struct {
	target string
	active bool
}

func (e *Engine) loadAliases() error {
	rows, err := e.db.Query(`SELECT address,target,active FROM aliases`)
	if err != nil {
		return err
	}
	defer rows.Close()
	e.aliases = map[string]aliasRecord{}
	for rows.Next() {
		var alias string
		var v aliasRecord
		if err = rows.Scan(&alias, &v.target, &v.active); err != nil {
			return err
		}
		_, exists := e.users[v.target]
		_, collides := e.users[alias]
		if !exists || collides || !sameDomain(alias, v.target) {
			return ErrInvalid
		}
		e.aliases[alias] = v
	}
	return rows.Err()
}

func sameDomain(alias, target string) bool {
	_, domain, _ := strings.Cut(target, "@")
	return valid(alias) && strings.HasSuffix(alias, "@"+domain)
}

func (e *Engine) SetAlias(target, alias string, active bool) error {
	target, alias = strings.ToLower(target), strings.ToLower(alias)
	if !sameDomain(alias, target) {
		return ErrInvalid
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.users[target]; !ok {
		return ErrMissing
	}
	if _, ok := e.users[alias]; ok {
		return ErrConflict
	}
	old, exists := e.aliases[alias]
	if exists && old.target != target {
		return ErrConflict
	}
	if !exists && !active {
		return ErrMissing
	}
	if exists && old.active == active {
		return nil
	}
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO aliases(address,target,active) VALUES(?,?,?) ON CONFLICT(address) DO UPDATE SET active=excluded.active`, alias, target, active); err != nil {
		return err
	}
	action := "alias_remove"
	if active {
		action = "alias_add"
	}
	if _, err = tx.Exec(`INSERT INTO mailbox_audit(action,address,detail) VALUES(?,?,?)`, action, target, alias); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	e.aliases[alias] = aliasRecord{target, active}
	select {
	case e.changed <- struct{}{}:
	default:
	}
	return nil
}

// Only LMTP resolves aliases. Login, password changes and sending still use
// the primary address and never see aliases as independent accounts.
func (e *Engine) recipient(addr string) string {
	addr = strings.ToLower(addr)
	if v, ok := e.aliases[addr]; ok && v.active {
		addr = v.target
	}
	if e.users[addr] {
		return addr
	}
	return ""
}

func (e *Engine) Recipient(addr string) string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.recipient(addr)
}

type MailboxInfo struct {
	Mailbox
	Used    *int64   `json:"used_bytes"`
	Aliases []string `json:"aliases"`
}

func (e *Engine) MailboxDetails(ctx context.Context) ([]MailboxInfo, error) {
	e.mu.RLock()
	list := make([]MailboxInfo, len(e.list))
	aliases := map[string][]string{}
	for addr, v := range e.aliases {
		if v.active {
			aliases[v.target] = append(aliases[v.target], addr)
		}
	}
	for i, m := range e.list {
		names := aliases[m.Address]
		sort.Strings(names)
		list[i] = MailboxInfo{Mailbox: m, Aliases: names}
	}
	e.mu.RUnlock()
	for i, m := range list {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a, err := store.OpenAccount(e.log, account(m.Address), false)
		if err != nil {
			continue
		}
		usage := store.DiskUsage{ID: 1}
		err = a.DB.Get(ctx, &usage)
		a.Close()
		if err == nil {
			list[i].Used = &usage.MessageSize
		}
	}
	return list, ctx.Err()
}

type AuditEntry struct {
	ID, At                  int64
	Action, Address, Detail string
}

func (e *Engine) MailboxAudit(ctx context.Context) ([]AuditEntry, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT id,at,action,address,detail FROM mailbox_audit ORDER BY id DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []AuditEntry{}
	for rows.Next() {
		var v AuditEntry
		if err = rows.Scan(&v.ID, &v.At, &v.Action, &v.Address, &v.Detail); err != nil {
			return nil, err
		}
		entries = append(entries, v)
	}
	return entries, rows.Err()
}

// Mox password writes and SQLite do not share a transaction. Record intent
// before touching credentials; interruption leaves an explicit pending entry.
func (e *Engine) resetPassword(addr, password string) error {
	res, err := e.db.Exec(`INSERT INTO mailbox_audit(action,address) VALUES('password_pending',?)`, addr)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	err = e.setPassword(addr, password)
	action := "password_failed"
	if err == nil {
		e.sessions.revoke(account(addr))
		action = "password"
	}
	_, auditErr := e.db.Exec(`UPDATE mailbox_audit SET action=? WHERE id=?`, action, id)
	return errors.Join(err, auditErr)
}
