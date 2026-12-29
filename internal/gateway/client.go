// Package gateway implements the signed instance API. There is no direct MX fallback.
package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// Do not share an identity between live instances.
type identity struct{ GatewayURL, InstanceCode, KeyID, PrivateKey string }
type Client struct {
	id   identity
	key  ed25519.PrivateKey
	http *http.Client
	dir  string
}

func httpClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func token() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func Open(dir string) (*Client, error) {
	b, err := os.ReadFile(filepath.Join(dir, "gateway-identity.json"))
	if err != nil {
		return nil, err
	}
	var id identity
	if err = json.Unmarshal(b, &id); err != nil {
		return nil, err
	}
	key, err := base64.RawURLEncoding.DecodeString(id.PrivateKey)
	if err != nil || len(key) != ed25519.PrivateKeySize || id.InstanceCode == "" || id.KeyID == "" || !validURL(id.GatewayURL) {
		return nil, errors.New("invalid Gateway identity or HTTPS URL")
	}
	return &Client{id, ed25519.PrivateKey(key), httpClient(), dir}, nil
}

// Register is explicit: a failed first launch must not continuously redeem a secret.
func Register(ctx context.Context, dir string) error {
	path := filepath.Join(dir, "gateway-identity.json")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("refusing to replace existing identity")
	}
	regPath := filepath.Join(dir, "registration.json")
	b, err := os.ReadFile(regPath)
	if err != nil {
		return err
	}
	var r struct {
		URL      string `json:"gateway_url"`
		Code     string `json:"instance_code"`
		Secret   string `json:"registration_secret"`
		Platform string `json:"platform"`
	}
	if json.Unmarshal(b, &r) != nil || !validURL(r.URL) || r.Code == "" || r.Secret == "" || r.Platform == "" {
		return errors.New("invalid registration.json (HTTPS required)")
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	id := identity{strings.TrimRight(r.URL, "/"), r.Code, token(), base64.RawURLEncoding.EncodeToString(key)}
	encoded, _ := json.Marshal(id)
	pending := path + ".pending"
	f, err := os.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(encoded); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	payload, _ := json.Marshal(map[string]string{"instance_code": r.Code, "key_id": id.KeyID, "platform": r.Platform, "registration_secret": r.Secret, "public_key": base64.RawURLEncoding.EncodeToString(pub)})
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", id.GatewayURL+"/v1/instances/register", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		return fmt.Errorf("registration HTTP %d; check pending identity before retrying", resp.StatusCode)
	}
	if err = os.Rename(pending, path); err != nil {
		return err
	}
	return os.Remove(regPath)
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader, digest []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.id.GatewayURL+path, body)
	if err != nil {
		return nil, err
	}
	ts, nonce := fmt.Sprint(time.Now().Unix()), token()
	raw := strings.Join([]string{method, req.URL.EscapedPath(), ts, nonce, hex.EncodeToString(digest)}, "\n")
	for k, v := range map[string]string{"Instance": c.id.InstanceCode, "Key-ID": c.id.KeyID, "Timestamp": ts, "Nonce": nonce, "Signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(c.key, []byte(raw)))} {
		req.Header.Set("X-Gateway-"+k, v)
	}
	return req, nil
}

var ErrRejected = errors.New("Gateway rejected submission")

// Sign the exact multipart wire bytes while spooling, not a second in-memory copy.
func (c *Client) Submit(ctx context.Context, from string, to []string, message io.Reader) error {
	if c == nil {
		return errors.New("Gateway not configured")
	}
	f, err := os.CreateTemp(c.dir, ".submit-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	w := multipart.NewWriter(io.MultiWriter(f, hash))
	if err = w.WriteField("mail_from", from); err != nil {
		return err
	}
	for _, r := range to {
		if err = w.WriteField("rcpt_to", r); err != nil {
			return err
		}
	}
	part, err := w.CreateFormFile("message", "message.eml")
	if err != nil {
		return err
	}
	if _, err = io.Copy(part, message); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := c.request(ctx, "POST", "/v1/outbound/messages", io.NewSectionReader(f, 0, size), hash.Sum(nil))
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 202 {
		return nil
	}
	var detail struct {
		Code int `json:"smtp_code"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&detail)
	if detail.Code/100 == 5 || resp.StatusCode == 400 || resp.StatusCode == 403 || resp.StatusCode == 413 {
		return ErrRejected
	}
	return fmt.Errorf("submission HTTP %d", resp.StatusCode)
}

func (c *Client) report(ctx context.Context, path string, v any, want int) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := c.request(ctx, "POST", "/v1/instances/"+path, bytes.NewReader(b), sum[:])
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("%s HTTP %d", path, resp.StatusCode)
	}
	return nil
}

func (c *Client) ReportLoop(ctx context.Context, addresses func() []string, changes <-chan struct{}, tunnel bool) {
	started := time.Now().UTC()
	if !tunnel {
		changes = nil
	}
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		if tunnel {
			current := addresses()
			hashes := make([]string, len(current))
			for i, a := range current {
				hashes[i] = fmt.Sprintf("%x", sha256.Sum256([]byte(a)))
			}
			if err := c.report(ctx, "lmtp-recipients", hashes, 204); err != nil {
				log.Print(err)
			}
		}
		if err := c.report(ctx, "heartbeat", map[string]any{"version": "2.0.0-dev", "started_at": started, "uptime_seconds": int64(time.Since(started).Seconds()), "components": map[string]any{"postmaster": map[string]string{"status": "healthy"}}}, 200); err != nil {
			log.Print(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-changes:
		case <-ticker.C:
		}
	}
}

// The returned listener accepts only Gateway-initiated LMTP streams. No TCP
// forwarding service or client-controlled destination exists in tunnel mode.
func (c *Client) Tunnel(ctx context.Context) (*yamux.Session, error) {
	sum := sha256.Sum256(nil)
	req, err := c.request(ctx, "GET", "/v1/instances/lmtp-tunnel", nil, sum[:])
	if err != nil {
		return nil, err
	}
	dial, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dial, req.URL.String(), &websocket.DialOptions{HTTPHeader: req.Header, HTTPClient: c.http})
	if err != nil {
		return nil, err
	}
	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 20 * time.Second
	session, err := yamux.Server(websocket.NetConn(ctx, ws, websocket.MessageBinary), cfg)
	if err != nil {
		ws.CloseNow()
	}
	return session, err
}
