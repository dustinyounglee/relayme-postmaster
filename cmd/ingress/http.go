package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const maxSize = 150 << 20

type envelope struct {
	ID, From, To, Digest string
	Size                 int64
}

func lowerHex(s string, n int) bool {
	if len(s) != n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (a *adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"code": code})
	}
	if r.Method != "POST" || r.RequestURI != "/v1/inbound" || r.TLS == nil {
		fail(404, "endpoint")
		return
	}
	if len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "message/rfc822" || len(r.Header.Values("Content-Encoding")) != 0 || len(r.Trailer) != 0 {
		fail(400, "format")
		return
	}
	var key, stamp, nonce, sizeText, signature string
	var e envelope
	fields := []string{"RM-INBOUND-1", "POST", "/v1/inbound"}

	for _, field := range []struct {
		name string
		dest *string
	}{
		{"Key", &key}, {"Time", &stamp}, {"Nonce", &nonce}, {"ID", &e.ID}, {"From", &e.From},
		{"To", &e.To}, {"Size", &sizeText}, {"SHA256", &e.Digest}, {"Signature", &signature},
	} {
		name := field.name
		v := r.Header.Values("X-RM-" + name)
		if len(v) != 1 || v[0] == "" || strings.ContainsAny(v[0], ", \t\r\n") {
			fail(400, "headers")
			return
		}
		*field.dest = v[0]
		if name != "Signature" {
			fields = append(fields, v[0])
		}
	}

	now := a.now().Unix()
	ts, err := strconv.ParseInt(stamp, 10, 64)
	k := a.keys[key]
	mac := hmac.New(sha256.New, k.secret)
	mac.Write([]byte(strings.Join(fields, "\n")))
	if k.route == nil || err != nil || strconv.FormatInt(ts, 10) != stamp || ts < now-300 || ts > now+300 || !hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		fail(401, "auth")
		return
	}
	size, err := strconv.ParseInt(sizeText, 10, 64)
	e.Size = size
	domain := domainOf(e.To)
	if err != nil || size < 1 || strconv.FormatInt(size, 10) != sizeText || !lowerHex(nonce, 32) || !strings.HasPrefix(e.ID, "rm1-") || !lowerHex(e.ID[4:], 64) || !lowerHex(e.Digest, 64) || domain == "" || (e.From != "<>" && domainOf(e.From) == "") {
		fail(400, "envelope")
		return
	}
	if domain != k.route.Domain {
		fail(403, "scope")
		return
	}
	if size > maxSize || r.ContentLength > maxSize {
		fail(413, "size")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != size {
		fail(400, "size")
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		fail(503, "busy")
		return
	}
	ok, err := a.reserve(key, nonce, ts, now)
	if err != nil {
		fail(503, "storage")
		return
	}
	if !ok {
		fail(409, "replay")
		return
	}
	if !k.route.allowed[strings.ToLower(e.To)] {
		fail(404, "recipient")
		return
	}
	err = a.store(r.Body, e, k.route, func() bool { return len(r.Trailer) == 0 })
	if errors.Is(err, errBody) {
		fail(400, "body")
		return
	}
	if errors.Is(err, errConflict) {
		fail(409, "conflict")
		return
	}
	if err != nil {
		fail(503, "storage")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
	json.NewEncoder(w).Encode(map[string]string{"id": e.ID, "status": "queued"})
}

var errBody = errors.New("invalid body")

func stage(f io.Writer, body io.Reader, e envelope) error {
	hash := sha256.New()
	buf := make([]byte, 64<<10)
	var prev byte
	var total int64
	reader := io.LimitReader(body, e.Size+1)
	for {
		n, err := reader.Read(buf)
		total += int64(n)
		if total > e.Size {
			return errBody
		}
		for _, b := range buf[:n] {
			if (prev == '\r') != (b == '\n') {
				return errBody
			}
			prev = b
		}
		hash.Write(buf[:n])
		if _, werr := f.Write(buf[:n]); werr != nil {
			return werr
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return errBody
		}
	}
	if total != e.Size || prev != '\n' || hex.EncodeToString(hash.Sum(nil)) != e.Digest {
		return errBody
	}
	return nil
}

// Both transports acknowledge only after the same durable queue transaction.
func (a *adapter) store(body io.Reader, e envelope, r *route, validEnd func() bool) error {
	f, err := os.CreateTemp(a.dir, ".upload-*")
	if err != nil {
		return err
	}
	defer f.Close()
	if err = os.Remove(f.Name()); err != nil {
		return err
	}
	if err = stage(f, body, e); err != nil {
		return err
	}
	if validEnd != nil && !validEnd() {
		return errBody
	}
	return a.enqueue(e, f, r.Target, r.ServerName, a.now().Unix())
}
