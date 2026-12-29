package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRecipientSnapshotRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snapshots := make(chan []string, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/instances/lmtp-recipients":
			var hashes []string
			if err := json.NewDecoder(r.Body).Decode(&hashes); err != nil {
				t.Error(err)
			}
			snapshots <- hashes
			w.WriteHeader(204)
		case "/v1/instances/heartbeat":
			w.WriteHeader(200)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := Client{http: srv.Client(), key: key, id: identity{GatewayURL: srv.URL}}
	changes := make(chan struct{})
	addresses := []string{"test@example.test"}
	done := make(chan struct{})
	go func() { defer close(done); c.ReportLoop(ctx, func() []string { return addresses }, changes, true) }()
	receive := func() []string {
		t.Helper()
		select {
		case v := <-snapshots:
			return v
		case <-ctx.Done():
			t.Fatal("snapshot timeout")
			return nil
		}
	}
	first := receive()
	if len(first) != 1 || first[0] != fmt.Sprintf("%x", sha256.Sum256([]byte(addresses[0]))) {
		t.Fatal(first)
	}
	addresses = nil
	select {
	case changes <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if v := receive(); v == nil || len(v) != 0 {
		t.Fatalf("expected empty array, got %#v", v)
	}
	cancel()
	<-done
}
