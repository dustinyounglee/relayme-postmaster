// Package overview defines the credential-free boundary between the receiver
// and the admin service. Never share the queue database or config directory.
package overview

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

type Submission struct {
	At        int64  `json:"at"`
	Trace     string `json:"trace"`
	Code      int    `json:"code"`
	ReplyLost bool   `json:"reply_lost"`
}

type Pull struct {
	Routes     int   `json:"routes"`
	Failed     int   `json:"failed"`
	Incomplete int   `json:"incomplete"`
	At         int64 `json:"at"`
	Retained   int   `json:"retained"`
}

type System struct {
	Submissions []Submission `json:"submissions"`
	Inbound     string       `json:"inbound"`
	Outbound    string       `json:"outbound"`
	Tunnel      string       `json:"tunnel"`
	Disk        *Disk        `json:"disk"`
	Snapshot    string       `json:"snapshot"`
	Queue       *Queue       `json:"queue"`
}

type Disk struct {
	Available uint64 `json:"available"`
	Total     uint64 `json:"total"`
}

type Queue struct {
	Pull       *Pull    `json:"pull,omitempty"`
	Mode       string   `json:"mode"`
	At         int64    `json:"at"`
	Pending    int64    `json:"pending"`
	Quarantine int64    `json:"quarantine"`
	Oldest     int64    `json:"oldest"`
	Recent     []Record `json:"recent"`
}

type Record struct {
	Number   int64  `json:"number"`
	Created  int64  `json:"created"`
	State    string `json:"state"`
	Attempts int64  `json:"attempts"`
}

const file = "ingress-status.json"

func (q Queue) Publish(dir string) error {
	f, err := os.CreateTemp(dir, ".status-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(q)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, file))
}

func Read(dir string, now time.Time) (string, *Queue) {
	if dir == "" {
		return "unconfigured", nil
	}
	f, err := os.Open(filepath.Join(dir, file))
	if err != nil {
		return "unavailable", nil
	}
	defer f.Close()
	var q Queue
	b, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(b) > 16384 || json.Unmarshal(b, &q) != nil || (q.Mode != "https" && q.Mode != "pull") || q.At <= 0 || q.Pending < 0 || q.Quarantine < 0 || len(q.Recent) > 20 {
		return "unavailable", nil
	}
	for _, r := range q.Recent {
		if r.State != "pending" && r.State != "done" && r.State != "quarantine" {
			return "unavailable", nil
		}
	}
	if age := now.Unix() - q.At; age > 45 || age < -5 {
		return "stale", nil
	}
	return "current", &q
}

// RelayInput deliberately excludes secrets; the write endpoint accepts the password separately.
type RelayInput struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Username string   `json:"username"`
	Senders  []string `json:"senders"`
}
type RelaySettings struct {
	RelayInput
	Revision string `json:"revision"`
	Editable bool   `json:"editable"`
}
