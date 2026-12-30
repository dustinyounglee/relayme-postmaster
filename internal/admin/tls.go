package admin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Only bootstrap an absent TLS directory. Never replace an operator's key.
func BootstrapTLS(dir, host string) error {
	dest := filepath.Join(dir, "tls")
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return err
	}
	temp, err := os.MkdirTemp(dir, ".new-tls-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host, "localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 3, 0), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return err
	}
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	for name, block := range map[string]*pem.Block{"fullchain.pem": {Type: "CERTIFICATE", Bytes: der}, "privkey.pem": {Type: "PRIVATE KEY", Bytes: priv}} {
		if err = os.WriteFile(filepath.Join(temp, name), pem.EncodeToMemory(block), 0600); err != nil {
			return err
		}
	}
	if err = os.Rename(temp, dest); err != nil {
		return fmt.Errorf("publish local TLS: %w", err)
	}
	log.Printf("Local self-signed certificate (3 months), SHA-256 %X; replace before production", sha256.Sum256(der))
	return nil
}
