package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const epoch = 1800000000

func testAdapter(t *testing.T) *adapter {
	t.Helper()
	var c config
	c.Listen = "localhost:9443"
	if err := json.Unmarshal([]byte(`{"Routes":[{"Domain":"example.test","Target":"localhost:10024","Recipients":["blind@example.test"],"Keys":[{"Name":"test-1","SecretHex":"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"}]}]}`), &c); err != nil {
		t.Fatal(err)
	}
	a, err := configure(c)
	if err != nil {
		t.Fatal(err)
	}
	a.queue, err = openQueue(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.now = func() time.Time { return time.Unix(epoch, 0) }
	return a
}

func request(a *adapter, raw []byte, i int, skew int, size int) *http.Request {
	r := httptest.NewRequest("POST", "/v1/inbound", bytes.NewReader(raw))
	r.TLS = &tls.ConnectionState{}
	r.Header.Set("Content-Type", "message/rfc822")
	values := []string{"test-1", fmt.Sprint(epoch + skew), fmt.Sprintf("%032x", i), "rm1-" + strings.Repeat("a", 64), "<>", "blind@example.test", fmt.Sprint(size), fmt.Sprintf("%x", sha256.Sum256(raw))}
	m := hmac.New(sha256.New, a.keys["test-1"].secret)
	fmt.Fprint(m, "RM-INBOUND-1\nPOST\n/v1/inbound\n", strings.Join(values, "\n"))
	values = append(values, fmt.Sprintf("%x", m.Sum(nil)))
	for n, k := range strings.Fields("Key Time Nonce ID From To Size SHA256 Signature") {
		r.Header.Set("X-RM-"+k, values[n])
	}
	return r
}

func status(a *adapter, r *http.Request) int {
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w.Code
}

func TestVectors(t *testing.T) {
	a := testAdapter(t)
	var v struct {
		MIMEBase64 []byte
		Requests   []struct{ Headers map[string]string }
	}
	b, err := os.ReadFile("../../internal/server/testdata/ingress-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, row := range v.Requests {
		r := request(a, v.MIMEBase64, 0, 0, 0)
		for k, v := range row.Headers {
			r.Header.Set("X-RM-"+k, v)
		}
		if got := status(a, r); got != 202 {
			t.Fatal(got)
		}
	}
	var n int
	if err = a.QueryRow("SELECT count(*) FROM jobs").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestValidation(t *testing.T) {
	a := testAdapter(t)
	raw := []byte("hello\r\n")
	for _, tc := range []struct{ skew, want int }{{-301, 401}, {301, 401}, {300, 202}, {-300, 202}} {
		if got := status(a, request(a, raw, tc.skew+400, tc.skew, len(raw))); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	for i, body := range []string{"a\n", "a\rb\r\n", "missing", "\r\r\n"} {
		if got := status(a, request(a, []byte(body), i, 0, len(body))); got != 400 {
			t.Fatal(got)
		}
	}
	r := request(a, raw, 8, 0, len(raw))
	r.Header.Add("X-RM-To", "blind@example.test")
	if got := status(a, r); got != 400 {
		t.Fatal(got)
	}
	r = request(a, raw, 9, 0, len(raw))
	r.Header.Set("X-RM-To", "unknown@example.test")
	if got := status(a, r); got != 401 {
		t.Fatal(got)
	}
	r = request(a, raw, 10, 0, len(raw))
	r.Body = http.NoBody
	if got := status(a, r); got != 400 {
		t.Fatal(got)
	}
	if got := status(a, request(a, raw, 11, 0, maxSize+1)); got != 413 {
		t.Fatal(got)
	}
	r = request(a, raw, 12, 0, len(raw))
	raw[0] = 'X'
	if got := status(a, r); got != 400 {
		t.Fatal(got)
	}
}

func TestConcurrentLease(t *testing.T) {
	a := testAdapter(t)
	raw := append(bytes.Repeat([]byte("x"), 257<<10), '\r', '\n')
	results := make(chan int, 8)
	for i := range 8 {
		go func() { results <- status(a, request(a, raw, i, 0, len(raw))) }()
	}
	for range 8 {
		if got := <-results; got != 202 {
			t.Fatal(got)
		}
	}
	j, err := a.claim(epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.claim(epoch + 359); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	next, err := a.claim(epoch + 360)
	if err != nil || next.ID != j.ID {
		t.Fatal(err)
	}
	if err = a.finish(j, "done", epoch); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = a.stream(context.Background(), next, &out); err != nil || !bytes.Equal(raw, out.Bytes()) {
		t.Fatal("stale worker removed new lease", err)
	}
	if err = a.finish(next, "quarantine", epoch); err != nil {
		t.Fatal(err)
	}
	if _, err = a.claim(epoch + 999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestFull(t *testing.T) {
	a := testAdapter(t)
	a.SetMaxOpenConns(1)
	// Force SQLITE_FULL during chunk insertion, after the nonce is committed.
	var pages int
	if err := a.QueryRow("PRAGMA max_page_count=12").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	raw := append(bytes.Repeat([]byte("a"), 512<<10), '\r', '\n')
	if got := status(a, request(a, raw, 1, 0, len(raw))); got != 503 {
		t.Fatal(got)
	}
	var n int
	if err := a.QueryRow("SELECT (SELECT count(*) FROM jobs)+(SELECT count(*) FROM chunks)").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if _, err := a.Exec("PRAGMA max_page_count=100000"); err != nil {
		t.Fatal(err)
	}
	if got := status(a, request(a, raw, 2, 0, len(raw))); got != 202 {
		t.Fatal(got)
	}
}

func TestTmpfsFull(t *testing.T) {
	if os.Getenv("INGRESS_SMALL_TMPFS") != "1" {
		t.Skip("requires a dedicated 4 MiB TMPDIR")
	}
	a := testAdapter(t)
	raw := append(bytes.Repeat([]byte("a"), 6<<20), '\r', '\n')
	if got := status(a, request(a, raw, 1, 0, len(raw))); got != 503 {
		t.Fatal(got)
	}
	if got := status(a, request(a, []byte("ok\r\n"), 2, 0, 4)); got != 202 {
		t.Fatal(got)
	}
}

func TestUnknownKeyAndDomain(t *testing.T) {
	a := testAdapter(t)
	for _, tc := range []struct {
		key, to string
		want    int
	}{{"other", "blind@example.test", 401}, {"test-1", "blind@unknown.test", 403}} {
		r := request(a, []byte("a\r\n"), 1, 0, 3)
		r.Header.Set("X-RM-Key", tc.key)
		r.Header.Set("X-RM-To", tc.to)
		m := hmac.New(sha256.New, a.keys["test-1"].secret)
		fmt.Fprint(m, "RM-INBOUND-1\nPOST\n/v1/inbound")
		for _, name := range strings.Fields("Key Time Nonce ID From To Size SHA256") {
			fmt.Fprint(m, "\n", r.Header.Get("X-RM-"+name))
		}
		r.Header.Set("X-RM-Signature", fmt.Sprintf("%x", m.Sum(nil)))
		if got := status(a, r); got != tc.want {
			t.Fatal(got)
		}
	}
}

func TestLarge(t *testing.T) {
	if os.Getenv("INGRESS_LARGE") != "1" {
		t.Skip("requires 1 GiB free temporary space")
	}
	a := testAdapter(t)
	raw := bytes.Repeat([]byte("aabbcc\r\n"), maxSize/8)
	if got := status(a, request(a, raw, 1, 0, len(raw))); got != 202 {
		t.Fatal(got)
	}
	j, err := a.claim(epoch)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.stream(context.Background(), j, io.Discard); err != nil {
		t.Fatal(err)
	}
}
