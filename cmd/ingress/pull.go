package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

type pullConfig struct {
	AccountID, Bucket, AccessKeyID, SecretAccessKey string
	IntervalSeconds                                 int
}

func (p *pullConfig) validate() error {
	if p.IntervalSeconds == 0 {
		p.IntervalSeconds = 60
	}
	if !lowerHex(p.AccountID, 32) || !label.MatchString(p.Bucket) || len(p.Bucket) < 3 || p.AccessKeyID == "" || p.SecretAccessKey == "" || p.IntervalSeconds < 5 || p.IntervalSeconds > 3600 {
		return errors.New("invalid R2 pull configuration")
	}
	return nil
}

var r2Client = &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (p *pullConfig) request(ctx context.Context, method, key string, query url.Values) (*http.Response, error) {
	u := url.URL{Scheme: "https", Host: p.AccountID + ".r2.cloudflarestorage.com", Path: "/" + p.Bucket + "/" + key, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(nil))
	req.Header.Set("X-Amz-Content-Sha256", sum)
	req.Header.Set("Accept-Encoding", "identity")
	cred := aws.Credentials{AccessKeyID: p.AccessKeyID, SecretAccessKey: p.SecretAccessKey}
	if err = v4.NewSigner().SignHTTP(ctx, cred, req, sum, "s3", "auto", time.Now().UTC()); err != nil {
		return nil, err
	}
	res, err := r2Client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 && !(method == http.MethodDelete && res.StatusCode == 204) {
		res.Body.Close()
		return nil, fmt.Errorf("R2 HTTP %d", res.StatusCode)
	}
	return res, nil
}

const pullPrefix = "pull/rm1-"

func validKey(key string) bool {
	return strings.HasPrefix(key, pullPrefix) && lowerHex(key[len(pullPrefix):], 64)
}

// Each object has an immutable, random key. Only the Worker can create jobs;
// a producer must never overwrite or recycle an existing delivery ID.
func (a *adapter) fetchJob(ctx context.Context, r *route, key string) error {
	if !validKey(key) {
		return errBody
	}
	res, err := r.Pull.request(ctx, "GET", key, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	meta := func(name string) string { return res.Header.Get("X-Amz-Meta-" + name) }
	size, err := strconv.ParseInt(meta("size"), 10, 64)
	if err != nil || size < 1 || size > 20<<20 || (res.ContentLength >= 0 && res.ContentLength != size) {
		return errBody
	}
	e := envelope{ID: strings.TrimPrefix(key, "pull/"), From: meta("from"), To: meta("to"), Size: size, Digest: meta("digest")}
	k := a.keys[meta("kid")]
	stamp := meta("created")
	created, err := strconv.ParseInt(stamp, 10, 64)
	now := a.now().Unix()
	if err != nil || created > now+300 || created <= now-7*day || k.route != r || !lowerHex(e.Digest, 64) {
		return errBody
	}
	if domainOf(e.To) != r.Domain || !r.allowed[strings.ToLower(e.To)] || (e.From != "<>" && domainOf(e.From) == "") {
		return errBody
	}
	mac := hmac.New(sha256.New, k.secret)
	fmt.Fprintf(mac, "RM-PULL-1\n%s\n%s\n%s\n%s\n%s\n%d\n%s", meta("kid"), stamp, e.ID, e.From, e.To, e.Size, e.Digest)
	if !hmac.Equal([]byte(meta("signature")), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return errBody
	}
	if err = a.store(res.Body, e, r, nil); err != nil {
		return err
	}
	// A crash or failed DELETE here replays the same (domain, ID) on restart.
	ack, err := r.Pull.request(ctx, "DELETE", key, nil)
	if err != nil {
		return err
	}
	return ack.Body.Close()
}

func (a *adapter) scan(ctx context.Context, r *route, cursor string) (next string, scanErr error) {
	retained := 0
	defer func() { r.scanState.page(cursor == "", next == "", retained, a.now().Unix(), scanErr) }()
	q := url.Values{"list-type": {"2"}, "prefix": {"pull/"}, "max-keys": {"32"}}
	if cursor != "" {
		q.Set("continuation-token", cursor)
	}
	res, err := r.Pull.request(ctx, "GET", "", q)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var page struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Keys                  []string `xml:"Contents>Key"`
		IsTruncated           bool
		NextContinuationToken string
	}
	if err = xml.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&page); err != nil {
		return "", err
	}
	if page.IsTruncated && (page.NextContinuationToken == "" || page.NextContinuationToken == cursor) {
		return "", errors.New("invalid R2 cursor")
	}
	for _, key := range page.Keys {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err = a.fetchJob(ctx, r, key); err != nil {
			retained++
			reason := "transfer"
			if errors.Is(err, errBody) {
				reason = "invalid-or-expired"
			} else if errors.Is(err, errConflict) {
				reason = "conflict"
			}
			log.Printf("R2 retained domain=%s object=%x reason=%s", r.Domain, sha256.Sum256([]byte(key)), reason)
		}
	}
	if page.IsTruncated {
		return page.NextContinuationToken, nil
	}
	return "", nil
}

func (a *adapter) poll(r *route) {
	cursor := ""
	delay := time.Duration(r.Pull.IntervalSeconds) * time.Second
	for {
		next, err := a.scan(context.Background(), r, cursor)
		cursor = next
		if err != nil {
			log.Printf("R2 listing failed domain=%s", r.Domain)
			time.Sleep(delay)
			delay = min(delay*2, max(15*time.Minute, time.Duration(r.Pull.IntervalSeconds)*time.Second))
			continue
		}
		delay = time.Duration(r.Pull.IntervalSeconds) * time.Second
		if cursor == "" {
			time.Sleep(delay)
		} else {
			time.Sleep(time.Second)
		}
	}
}
