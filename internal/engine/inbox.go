package engine

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/mjl-/mox/store"
	"xmjl.nl/bstore"
)

type Letter struct {
	ID, Size int64
	Received time.Time
}

// Only the Inbox is shared. Never serialize store.Message or mark mail seen.
func (e *Engine) Inbox(ctx context.Context, uid int64, address string, message int64) (letters []Letter, reader io.ReadCloser, err error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var allowed bool
	err = e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailboxes m JOIN staff s ON s.id=? AND s.active=1 WHERE m.address=? AND m.enabled=1 AND (m.owner=s.id OR EXISTS(SELECT 1 FROM shares WHERE address=m.address AND reader=s.id)))`, uid, address).Scan(&allowed)
	if err != nil {
		return
	}
	if !allowed {
		return nil, nil, ErrForbidden
	}
	a, err := store.OpenAccount(e.log, account(address), true)
	if err != nil {
		return
	}
	defer a.Close()
	letters = []Letter{}
	a.WithRLock(func() {
		err = a.DB.Read(ctx, func(tx *bstore.Tx) error {
			mb, err := a.MailboxFind(tx, "Inbox")
			if err != nil {
				return err
			}
			if mb == nil {
				return ErrMissing
			}
			if message == 0 {
				msgs, err := bstore.QueryTx[store.Message](tx).FilterEqual("MailboxID", mb.ID).FilterEqual("Expunged", false).SortDesc("ID").Limit(50).List()
				if err != nil {
					return err
				}
				for _, m := range msgs {
					letters = append(letters, Letter{m.ID, m.Size, m.Received})
				}
				return nil
			}
			m := store.Message{ID: message}
			err = tx.Get(&m)
			if errors.Is(err, bstore.ErrAbsent) {
				return ErrMissing
			}
			if err != nil {
				return err
			}
			if m.Expunged || m.MailboxID != mb.ID {
				return ErrMissing
			}
			// Pin the file before releasing the lock, never hold locks across a slow download.
			r := a.MessageReader(m)
			if m.Size > int64(len(m.MsgPrefix)) {
				if _, err = r.ReadAt(make([]byte, 1), m.Size-1); err != nil {
					r.Close()
					return err
				}
			}
			reader = r
			return nil
		})
	})
	return
}
