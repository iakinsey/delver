package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"
)

// The private loopback workload also contains captured HTTPS origins. Give
// those origins real TLS verification against an ephemeral fixture CA rather
// than disabling certificate checks or forwarding TLS to the HTTP listener.
func ceilingTLS() (*tls.Config, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Delver isolated fixture"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	ca, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	var mu sync.Mutex
	cache := map[string]*tls.Certificate{}
	config := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		host := strings.ToLower(hello.ServerName)
		if !strings.HasSuffix(host, ".onion") || len(host) > 253 || strings.ContainsAny(host, "/:@ \t\r\n") {
			return nil, errors.New("fixture TLS requires a scoped hostname")
		}
		mu.Lock()
		defer mu.Unlock()
		if cert := cache[host]; cert != nil {
			return cert, nil
		}
		serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if err != nil {
			return nil, err
		}
		leaf := &x509.Certificate{SerialNumber: serial, DNSNames: []string{host}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		raw, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
		if err != nil {
			return nil, err
		}
		cert := &tls.Certificate{Certificate: [][]byte{raw, der}, PrivateKey: key}
		// This rebuildable fixture cache is bounded independently of captured
		// host count. Eviction changes neither certificates' validity nor data.
		if len(cache) >= 128 {
			clear(cache)
		}
		cache[host] = cert
		return cert, nil
	}}
	return config, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}
