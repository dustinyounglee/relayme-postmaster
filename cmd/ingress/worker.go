package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	smtp "github.com/emersion/go-smtp"
)

func (a *adapter) run() {
	var cleanup int64
	for {
		now := a.now().Unix()
		if now >= cleanup {
			if _, err := a.Exec(`DELETE FROM nonce WHERE expires<?`, now); err != nil {
				log.Print("nonce cleanup failed")
			}
			if _, err := a.Exec(`DELETE FROM jobs WHERE state='done' AND due<?`, now-30*day); err != nil {
				log.Print("receipt cleanup failed")
			}
			cleanup = now + 600
		}
		j, err := a.claim(now)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.Print("queue claim failed")
			}
			time.Sleep(time.Second)
			continue
		}
		state, due := "quarantine", now
		if now < j.created+7*day {
			err = a.deliver(j)
			due = a.now().Unix()
			var reply *smtp.SMTPError
			switch {
			case err == nil:
				state = "done"
			case errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600:
			default:
				state = "pending"
				delay := min(int64(1800), 5<<min(j.attempts-1, 9))
				due = min(j.created+7*day, due+delay+rand.Int64N(delay))
			}
		}
		if state != "done" {
			log.Printf("job=%d state=%s attempt=%d", j.num, state, j.attempts)
		}
		if err = a.finish(j, state, due); err != nil {
			log.Printf("job=%d queue update failed", j.num)
			time.Sleep(time.Second)
		}
	}
}

func (a *adapter) deliver(j job) error {
	r := a.routes[domainOf(j.To)]
	if r == nil || r.Target != j.target || r.ServerName != j.server || !r.allowed[strings.ToLower(j.To)] {
		return errors.New("route disabled or changed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: r.tls}
	conn, err := d.DialContext(ctx, "tcp", r.Target)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	c := smtp.NewClientLMTP(conn)
	c.CommandTimeout = 30 * time.Second
	c.SubmissionTimeout = time.Minute
	if ok, _ := c.Extension("DSN"); !ok {
		return errors.New("DSN required")
	}
	from := j.From
	if from == "<>" {
		from = ""
	}
	if err = c.Mail(from, &smtp.MailOptions{Size: j.Size, EnvelopeID: j.ID}); err != nil {
		return err
	}
	if err = c.Rcpt(j.To, nil); err != nil {
		return err
	}
	data, err := c.Data()
	if err != nil {
		return err
	}
	// Never send the terminating dot for a truncated or corrupt queue record.
	if err = a.stream(ctx, j, data); err != nil {
		return err
	}
	_, err = data.CloseWithLMTPResponse()
	return err
}

func (q *queue) stream(ctx context.Context, j job, w io.Writer) error {
	rows, err := q.QueryContext(ctx, `SELECT data FROM chunks WHERE job=? ORDER BY seq`, j.num)
	if err != nil {
		return err
	}
	defer rows.Close()
	h := sha256.New()
	out := io.MultiWriter(w, h)
	var total int64
	for rows.Next() {
		var part []byte
		if err = rows.Scan(&part); err != nil {
			return err
		}
		n, err := out.Write(part)
		if err != nil {
			return err
		}
		total += int64(n)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if total != j.Size || hex.EncodeToString(h.Sum(nil)) != j.Digest {
		return errors.New("invalid queue body")
	}
	return nil
}
