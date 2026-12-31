package main

import (
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const day = 86400

var errConflict = errors.New("immutable envelope conflict")

type queue struct {
	*sql.DB
	dir string
}

func openQueue(dir string) (*queue, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "ingress.db")}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(12)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS nonce(k TEXT,n TEXT,expires INTEGER,PRIMARY KEY(k,n));
 CREATE INDEX IF NOT EXISTS expiry ON nonce(expires);
 CREATE TABLE IF NOT EXISTS jobs(num INTEGER PRIMARY KEY AUTOINCREMENT,domain TEXT,id TEXT,sender TEXT,recipient TEXT,digest TEXT,size INTEGER,target TEXT,server TEXT,created INTEGER,due INTEGER,attempts INTEGER DEFAULT 0,state TEXT DEFAULT 'pending',UNIQUE(domain,id));
 CREATE INDEX IF NOT EXISTS ready ON jobs(state,due);
 CREATE TABLE IF NOT EXISTS chunks(job INTEGER REFERENCES jobs(num) ON DELETE CASCADE,seq INTEGER,data BLOB,PRIMARY KEY(job,seq));`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &queue{db, dir}, nil
}

func (q *queue) reserve(key, nonce string, stamp, now int64) (bool, error) {
	res, err := q.Exec(`INSERT INTO nonce VALUES(?,?,?) ON CONFLICT(k,n) DO UPDATE SET expires=excluded.expires WHERE expires<?`, key, nonce, stamp+300, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// The upload is complete before taking the SQLite writer lock. No committed
// metadata can point to an incomplete MIME stream, even after power loss.
func (q *queue) enqueue(e envelope, f *os.File, target, server string, now int64) error {
	tx, err := q.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	domain := domainOf(e.To)
	var prior envelope
	err = tx.QueryRow(`SELECT id,sender,recipient,digest,size FROM jobs WHERE domain=? AND id=?`, domain, e.ID).Scan(&prior.ID, &prior.From, &prior.To, &prior.Digest, &prior.Size)
	if err == nil {
		if prior != e {
			return errConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.Exec(`INSERT INTO jobs(domain,id,sender,recipient,digest,size,target,server,created,due) VALUES(?,?,?,?,?,?,?,?,?,?)`, domain, e.ID, e.From, e.To, e.Digest, e.Size, target, server, now, now)
	if err != nil {
		return err
	}
	num, err := res.LastInsertId()
	if err != nil {
		return err
	}
	buf := make([]byte, 128<<10)
	for pos := int64(0); pos < e.Size; {
		part := buf[:min(int64(len(buf)), e.Size-pos)]
		n, err := f.ReadAt(part, pos)
		if err != nil {
			return err
		}
		if n != len(part) {
			return io.ErrUnexpectedEOF
		}
		if _, err = tx.Exec(`INSERT INTO chunks VALUES(?,?,?)`, num, pos, part); err != nil {
			return err
		}
		pos += int64(n)
	}
	return tx.Commit()
}

type job struct {
	envelope
	num, created, attempts int64
	target, server         string
}

// A lease lasts longer than the hard network deadline. The attempt number
// fences late completions if another worker has reclaimed this job.
func (q *queue) claim(now int64) (j job, err error) {
	err = q.QueryRow(`UPDATE jobs SET due=?,attempts=attempts+1 WHERE num=(SELECT num FROM jobs WHERE state='pending' AND due<=? ORDER BY due,num LIMIT 1) RETURNING num,id,sender,recipient,digest,size,target,server,created,attempts`, now+360, now).Scan(&j.num, &j.ID, &j.From, &j.To, &j.Digest, &j.Size, &j.target, &j.server, &j.created, &j.attempts)
	return
}

func (q *queue) finish(j job, state string, due int64) error {
	tx, err := q.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE jobs SET state=?,due=? WHERE num=? AND attempts=? AND state='pending'`, state, due, j.num, j.attempts)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if state == "done" {
		if _, err = tx.Exec(`DELETE FROM chunks WHERE job=?`, j.num); err != nil {
			return err
		}
	}
	return tx.Commit()
}
