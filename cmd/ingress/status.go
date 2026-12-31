package main

import (
	"context"
	"database/sql"
	"log"
	"sync"
	"time"

	"github.com/dustinyounglee/relayme-postmaster/internal/overview"
)

func (q *queue) snapshot(mode string) (overview.Queue, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := overview.Queue{Mode: mode, At: time.Now().Unix(), Recent: []overview.Record{}}
	// One statement gives a consistent view without holding a transaction while
	// the status file is published. No MIME, address, key or target is queried.
	rows, err := q.QueryContext(ctx, `WITH counts AS (
 SELECT (SELECT count(*) FROM jobs WHERE state='pending'),
 (SELECT count(*) FROM jobs WHERE state='quarantine'),
 (SELECT coalesce(min(created),0) FROM jobs WHERE state='pending'))
 SELECT * FROM counts LEFT JOIN (SELECT num,created,state,attempts FROM jobs ORDER BY num DESC LIMIT 20) ON true ORDER BY num DESC`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var n, created, attempts sql.NullInt64
		var state sql.NullString
		if err = rows.Scan(&s.Pending, &s.Quarantine, &s.Oldest, &n, &created, &state, &attempts); err != nil {
			return s, err
		}
		if n.Valid {
			s.Recent = append(s.Recent, overview.Record{Number: n.Int64, Created: created.Int64, State: state.String, Attempts: attempts.Int64})
		}
	}
	return s, rows.Err()
}

func (a *adapter) publishLoop(dir, mode string) {
	for {
		s, err := a.snapshot(mode)
		if mode == "pull" {
			s.Pull = a.pullSummary(a.now().Unix())
		}
		if err == nil {
			err = s.Publish(dir)
		}
		if err != nil {
			log.Print("ingress status publication failed")
		}
		time.Sleep(10 * time.Second)
	}
}

// One poller per route. Never report a partial page or a failed list as an
// empty bucket. Retained means failed to process OR failed to acknowledge.
type pullState struct {
	mu                sync.Mutex
	failed            bool
	at                int64
	partial, retained int
}

func (s *pullState) page(first, last bool, n int, now int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if first {
		s.partial = 0
	}
	if err != nil {
		s.failed = true
		return
	}
	s.partial += n
	if last {
		s.at = now
		s.retained = s.partial
		s.failed = false
	}
}

func (a *adapter) pullSummary(now int64) *overview.Pull {
	summary := &overview.Pull{}
	for _, r := range a.routes {
		if r.Pull == nil {
			continue
		}
		summary.Routes++
		s := &r.scanState
		s.mu.Lock()
		switch {
		case s.failed:
			summary.Failed++
		case s.at == 0 || now-s.at > int64(r.Pull.IntervalSeconds)+120 || now < s.at:
			summary.Incomplete++
		default:
			summary.Retained += s.retained
			if summary.At == 0 || s.at < summary.At {
				summary.At = s.at
			}
		}
		s.mu.Unlock()
	}
	return summary
}
