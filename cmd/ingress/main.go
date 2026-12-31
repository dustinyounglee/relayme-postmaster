// Command ingress accepts signed messages independently of Postmaster and Gateway.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

type config struct {
	Listen, Cert, KeyFile, Data string
	Routes                      []route
}

type route struct {
	Domain, Target, ServerName, CA string
	Recipients                     []string
	Pull                           *pullConfig
	scanState                      pullState
	Keys                           []struct{ Name, SecretHex string }
	tls                            *tls.Config
	allowed                        map[string]bool
}

type credential struct {
	secret []byte
	route  *route
}

type adapter struct {
	*queue
	keys   map[string]credential
	routes map[string]*route
	now    func() time.Time
	slots  chan struct{}
}

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var atom = regexp.MustCompile("^[a-zA-Z0-9!#$%&'*+/=?^_`{|}~-]+$")
var keyName = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func domainOf(addr string) string {
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || len(addr) > 254 || len(local) > 64 || len(domain) > 253 {
		return ""
	}
	for part := range strings.SplitSeq(local, ".") {
		if !atom.MatchString(part) {
			return ""
		}
	}
	for part := range strings.SplitSeq(domain, ".") {
		if !label.MatchString(part) {
			return ""
		}
	}
	return domain
}

func configure(c config) (*adapter, error) {
	a := &adapter{keys: map[string]credential{}, routes: map[string]*route{}, now: time.Now, slots: make(chan struct{}, 8)}
	used := map[string]bool{}
	buckets := map[string]bool{}
	accessKeys := map[string]bool{}
	for i := range c.Routes {
		r := &c.Routes[i]
		host, port, err := net.SplitHostPort(r.Target)
		if err != nil || host == "" || port == "" || r.Domain == "" || a.routes[r.Domain] != nil || len(r.Keys) == 0 || len(r.Recipients) == 0 {
			return nil, fmt.Errorf("invalid or duplicate route %d", i)
		}
		if r.ServerName == "" {
			r.ServerName = host
		}
		r.tls = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: r.ServerName}
		if r.CA != "" {
			pem, err := os.ReadFile(r.CA)
			if err != nil {
				return nil, err
			}
			r.tls.RootCAs = x509.NewCertPool()
			if !r.tls.RootCAs.AppendCertsFromPEM(pem) {
				return nil, errors.New("invalid CA")
			}
		}
		r.allowed = map[string]bool{}
		for _, addr := range r.Recipients {
			if domainOf(addr) != r.Domain {
				return nil, errors.New("recipient outside route")
			}
			r.allowed[strings.ToLower(addr)] = true
		}
		for _, k := range r.Keys {
			secret, err := hex.DecodeString(k.SecretHex)
			if err != nil || len(secret) != 32 || !keyName.MatchString(k.Name) || a.keys[k.Name].route != nil || used[string(secret)] {
				return nil, errors.New("invalid or reused key")
			}
			used[string(secret)] = true
			a.keys[k.Name] = credential{secret, r}
		}
		if r.Pull != nil {
			if c.Listen != "" || c.Cert != "" || c.KeyFile != "" {
				return nil, errors.New("pull mode must not configure an HTTPS listener")
			}
			if err := r.Pull.validate(); err != nil {
				return nil, err
			}
			id := r.Pull.AccountID + "/" + r.Pull.Bucket
			if buckets[id] || accessKeys[r.Pull.AccessKeyID] {
				return nil, errors.New("use a separate pull bucket and access key per domain")
			}
			buckets[id] = true
			accessKeys[r.Pull.AccessKeyID] = true
		} else if c.Listen == "" {
			return nil, errors.New("all routes must specify Pull when Listen is omitted")
		}
		a.routes[r.Domain] = r
	}
	if len(a.routes) == 0 {
		return nil, errors.New("no routes")
	}
	return a, nil
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: ingress CONFIG.json")
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var c config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF || c.Data == "" {
		log.Fatal("invalid ingress configuration")
	}
	if c.Listen == "" {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			log.Fatal("R2 config must be a private file (0600)")
		}
	}
	f.Close()
	a, err := configure(c)
	if err != nil {
		log.Fatal(err)
	}
	a.queue, err = openQueue(c.Data)
	if err != nil {
		log.Fatal(err)
	}
	if dir := os.Getenv("PM_STATUS_DIR"); dir != "" {
		mode := "https"
		if c.Listen == "" {
			mode = "pull"
		}
		go a.publishLoop(dir, mode)
	}
	if c.Listen == "" {
		for _, r := range a.routes {
			go a.poll(r)
		}
		log.Print("R2 pull mode: HTTPS listener disabled")
		a.run()
		return
	}
	pair, err := tls.LoadX509KeyPair(c.Cert, c.KeyFile)
	if err != nil {
		log.Fatal(err)
	}
	s := http.Server{
		Addr: c.Listen, Handler: a,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute,
		WriteTimeout: 6 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}},
	}
	go a.run()
	log.Fatal(s.ListenAndServeTLS("", ""))
}
