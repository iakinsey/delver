package main

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCeilingTLSAuthenticatesExactHostAndRequiresItsPrivateCA(t *testing.T) {
	config, ca, err := ceilingTLS()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "controlled") }))
	server.TLS = config
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("fixture root could not be loaded")
	}
	for _, host := range []string{"alpha.onion", "sub.alpha.onion"} {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12}}
		client := &http.Client{Transport: transport}
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(host, err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		transport.CloseIdleConnections()
		if err != nil || string(body) != "controlled" {
			t.Fatal(string(body), err)
		}
	}
	for _, c := range []*tls.Config{{RootCAs: x509.NewCertPool(), ServerName: "alpha.onion"}, {RootCAs: roots, ServerName: "outside.test"}} {
		transport := &http.Transport{TLSClientConfig: c}
		client := &http.Client{Transport: transport}
		if response, err := client.Get(server.URL); err == nil {
			response.Body.Close()
			t.Fatal("fixture accepted untrusted CA or out-of-scope hostname")
		}
		transport.CloseIdleConnections()
	}
	cert, err := config.GetCertificate(&tls.ClientHelloInfo{ServerName: "alpha.onion"})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.VerifyHostname("beta.onion") == nil {
		t.Fatal("fixture leaf does not bind its exact host", err)
	}
}
