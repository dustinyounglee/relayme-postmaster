package engine

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/mjl-/mox/store"
	"xmjl.nl/bstore"
)

// Each Mox account has its own database. A receipt survives moves, deletion
// and restarts. The retention window must exceed the upstream queue lifetime.
type DeliveryReceipt struct {
	ID       string
	Received time.Time `bstore:"index"`
}

func init() { store.DBTypes = append(store.DBTypes, DeliveryReceipt{}) }

// Keep the receipt and the Mox UID/mailbox metadata in the SAME bstore
// transaction. Broadcast only after commit, as in Account.DeliverMailbox.
// Caller serializes with Mox's account write lock.
func (e *Engine) deliverOnce(a *store.Account, msg *store.Message, f *os.File, id string) error {
	if id == "" {
		return a.DeliverMailbox(e.log, "Inbox", "", msg, f)
	}
	var changes []store.Change
	err := a.DB.Write(context.Background(), func(tx *bstore.Tx) error {
		receipt := DeliveryReceipt{ID: id}
		if err := tx.Get(&receipt); err == nil {
			return nil
		} else if !errors.Is(err, bstore.ErrAbsent) {
			return err
		}
		if _, err := bstore.QueryTx[DeliveryReceipt](tx).FilterLess("Received", msg.Received.Add(-30*24*time.Hour)).Limit(32).Delete(); err != nil {
			return err
		}
		receipt.Received = msg.Received
		if err := tx.Insert(&receipt); err != nil {
			return err
		}
		mb, created, err := a.MailboxEnsure(tx, "Inbox", true, store.SpecialUse{}, &msg.ModSeq)
		if err != nil {
			return err
		}
		msg.CreateSeq = msg.ModSeq
		if err = a.MessageAdd(e.log, tx, &mb, msg, f, store.AddOpts{}); err != nil {
			return err
		}
		if err = tx.Update(&mb); err != nil {
			return err
		}
		changes = append(created, msg.ChangeAddUID(mb), mb.ChangeCounts())
		return nil
	})
	if err != nil {
		if msg.ID != 0 {
			e.log.Check(os.Remove(a.MessagePath(msg.ID)), "remove rolled back message")
		}
		return err
	}
	if len(changes) > 0 {
		store.BroadcastChanges(a, changes)
	}
	return nil
}
