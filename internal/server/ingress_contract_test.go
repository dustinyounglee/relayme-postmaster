package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Check the published Python-generated vectors independently of any HTTP adapter.
func TestIngressV1Vectors(t *testing.T) {
	var v struct {
		KeyHex     string
		MIMEBase64 []byte
		Requests   []struct {
			Name    string
			Headers map[string]string
		}
	}
	b, err := os.ReadFile("testdata/ingress-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	key, err := hex.DecodeString(v.KeyHex)
	if err != nil || len(key) != 32 {
		t.Fatal("invalid fixture key")
	}
	raw := v.MIMEBase64
	if len(v.Requests) != 4 || !strings.HasSuffix(string(raw), "\r\n") || strings.Contains(string(raw), "blind@example.test") {
		t.Fatal("expected four blind-recipient vectors with final CRLF")
	}
	ids := map[string]string{}
	nonces := map[string]bool{}
	for _, r := range v.Requests {
		h := r.Headers
		if !taskID.MatchString(h["ID"]) || nonces[h["Nonce"]] || h["To"] != "blind@example.test" || (h["From"] == "<>") != (r.Name == "null") {
			t.Fatalf("%s: invalid envelope or attempt", r.Name)
		}
		ids[r.Name] = h["ID"]
		nonces[h["Nonce"]] = true
		if h["Size"] != strconv.Itoa(len(raw)) || h["SHA256"] != fmt.Sprintf("%x", sha256.Sum256(raw)) {
			t.Fatalf("%s: MIME mismatch", r.Name)
		}
		mac := hmac.New(sha256.New, key)
		fmt.Fprint(mac, "RM-INBOUND-1\nPOST\n/v1/inbound")
		for _, field := range []string{"Key", "Time", "Nonce", "ID", "From", "To", "Size", "SHA256"} {
			fmt.Fprint(mac, "\n", h[field])
		}
		if hex.EncodeToString(mac.Sum(nil)) != h["Signature"] {
			t.Fatalf("%s: signature mismatch", r.Name)
		}
	}
	if ids["blind"] == "" || ids["blind"] != ids["retry"] || ids["resend"] == "" || ids["resend"] == ids["blind"] || ids["null"] == "" || ids["null"] == ids["blind"] || ids["null"] == ids["resend"] {
		t.Fatal("only retries should reuse the original ENVID")
	}
}
