package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPullRecovery(t *testing.T) {
	a := testAdapter(t)
	r := a.routes["example.test"]
	r.Pull = &pullConfig{AccountID: strings.Repeat("1", 32), Bucket: "fixture", AccessKeyID: "sample", SecretAccessKey: "dummy"}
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
	h := v.Requests[3].Headers
	key := "pull/" + h["ID"]
	// Generated with pullMetadata() in the Worker using the published null-sender vector.
	const sig = "d3ef45b65972b70359516d69694e1d835e8e9ca5cd7af68d129cfdcdc640dd88"
	mode := "offline"
	deletes := 0
	old := r2Client.Transport
	t.Cleanup(func() { r2Client.Transport = old })
	r2Client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != r.Pull.AccountID+".r2.cloudflarestorage.com" || !strings.Contains(req.Header.Get("Authorization"), "/auto/s3/aws4_request") {
			t.Fatal("unexpected R2 request")
		}
		if mode == "offline" {
			return nil, errors.New("offline")
		}
		res := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}
		if req.URL.Path == "/fixture/" {
			q := req.URL.Query()
			if q.Get("prefix") != "pull/" || q.Get("list-type") != "2" {
				t.Fatal(q)
			}
			xml := `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next+/=</NextContinuationToken><Contents><Key>pull/../other</Key></Contents></ListBucketResult>`
			if q.Get("continuation-token") == "next+/=" {
				xml = `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>` + key + `</Key></Contents></ListBucketResult>`
			}
			res.Body = io.NopCloser(strings.NewReader(xml))
			return res, nil
		}
		if req.URL.Path != "/fixture/"+key {
			t.Fatal(req.URL.Path)
		}
		if req.Method == "DELETE" {
			var n int
			if err := a.QueryRow("SELECT count(*) FROM jobs").Scan(&n); err != nil || n != 1 {
				t.Fatal("delete before commit", err, n)
			}
			deletes++
			if deletes == 1 {
				res.StatusCode = 503
			} else {
				res.StatusCode = 204
			}
			return res, nil
		}
		for k, v := range map[string]string{"kid": h["Key"], "created": fmt.Sprint(epoch), "from": h["From"], "to": h["To"], "size": h["Size"], "digest": h["SHA256"], "signature": sig} {
			res.Header.Set("X-Amz-Meta-"+k, v)
		}
		raw := bytes.Clone(v.MIMEBase64)
		switch mode {
		case "forged":
			res.Header.Set("X-Amz-Meta-Signature", "bad")
		case "cross":
			res.Header.Set("X-Amz-Meta-To", "blind@other.test")
		case "corrupt":
			raw[0] ^= 1
		case "redirect":
			res.StatusCode = 307
			res.Header.Set("Location", "https://other.test")
		}
		res.Body = io.NopCloser(bytes.NewReader(raw))
		res.ContentLength = int64(len(raw))
		return res, nil
	})
	if _, err := a.scan(t.Context(), r, ""); err == nil {
		t.Fatal("offline")
	}
	if v := a.pullSummary(epoch); v.Failed != 1 {
		t.Fatal(v)
	}
	for _, m := range []string{"forged", "cross", "corrupt", "redirect", "expired", "disk"} {
		mode = m
		if m == "expired" {
			a.now = func() time.Time { return time.Unix(epoch+7*day, 0) }
		}
		if m == "disk" {
			if _, err = a.Exec(`CREATE TRIGGER full BEFORE INSERT ON chunks BEGIN SELECT RAISE(ABORT,'full');END`); err != nil {
				t.Fatal(err)
			}
		}
		if err = a.fetchJob(t.Context(), r, key); err == nil || deletes != 0 {
			t.Fatal(m)
		}
		a.now = func() time.Time { return time.Unix(epoch, 0) }
	}
	if _, err = a.Exec("DROP TRIGGER full"); err != nil {
		t.Fatal(err)
	}
	mode = "ok"
	cursor, err := a.scan(t.Context(), r, "")
	if err != nil || cursor != "next+/=" {
		t.Fatal(cursor, err)
	}
	if cursor, err = a.scan(t.Context(), r, cursor); err != nil || cursor != "" || deletes != 1 {
		t.Fatal(cursor, err, deletes)
	}
	if v := a.pullSummary(epoch); v.Failed != 0 || v.Retained != 2 || v.At != epoch {
		t.Fatal(v)
	}
	if v := a.pullSummary(epoch + 121); v.Incomplete != 1 {
		t.Fatal(v)
	}
	dir := a.dir
	a.Close()
	a.queue, err = openQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.fetchJob(t.Context(), r, key); err != nil || deletes != 2 {
		t.Fatal(err, deletes)
	}
	j, err := a.claim(epoch)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = a.stream(t.Context(), j, &buf); err != nil || !bytes.Equal(buf.Bytes(), v.MIMEBase64) {
		t.Fatal("MIME changed", err)
	}
}

func TestPullConfig(t *testing.T) {
	var c config
	b, err := os.ReadFile("../../deploy/cloudflare/pull.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	r := &c.Routes[0]
	r.CA = ""
	r.Pull.AccountID = strings.Repeat("a", 32)
	r.Keys[0].SecretHex = strings.Repeat("a", 64)
	if _, err = configure(c); err != nil {
		t.Fatal(err)
	}
	c.Listen = ":443"
	if _, err = configure(c); err == nil {
		t.Fatal("mixed mode")
	}
	c.Listen = ""
	r.Pull.Bucket = "../evil"
	if _, err = configure(c); err == nil {
		t.Fatal("unsafe bucket")
	}
}

// TestPullProcess is invoked by tests/pull.py. Restrict the fake R2 CA to the
// test executable; the production client always uses system trust roots.
func TestPullProcess(t *testing.T) {
	cfg := os.Getenv("TEST_PULL_CONFIG")
	if cfg == "" {
		t.Skip("tests/pull.py only")
	}
	pem, err := os.ReadFile(os.Getenv("TEST_PULL_CA"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("invalid test CA")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	r2Client.Transport = tr
	os.Args = []string{"ingress", cfg}
	main()
}
