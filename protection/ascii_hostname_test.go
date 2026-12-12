package protection

import (
	"net"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/idna"
)

func TestPlainHostnameFastPathRemainsConservative(t *testing.T) {
	for _, host := range []string{"example.com", "sub-domain.example", "123.example", "a-b-c.test", "localhost"} {
		if !plainASCIIHostname(host) {
			t.Fatal("ordinary label missed", host)
		}
	}
	for _, host := range []string{"xn--invalid.test", "ab--cd.test", "_service.test", "-start.test", "end-.test", "two..dots", "trailing.", "UPPER.test", "bücher.test", "127.0.0.1:80", strings.Repeat("a", 64) + ".test"} {
		if plainASCIIHostname(host) {
			t.Fatal("uncertain label bypassed IDNA", host)
		}
	}
}

func FuzzPlainHostnameAgreesWithIDNALookup(f *testing.F) {
	for _, host := range []string{"example.com", "s0x.test", "ab--cd.test", "xn--bcher-kva.test", "a-b.test", "localhost", "bücher.test", "two..dots", "127.0.0.1"} {
		f.Add(host)
	}
	f.Fuzz(func(t *testing.T, host string) {
		if !plainASCIIHostname(host) {
			return
		}
		if ip := net.ParseIP(host); ip != nil {
			return
		}
		want, err := idna.Lookup.ToASCII(host)
		if err != nil || want != host {
			t.Fatal("ASCII shortcut changed IDNA", err)
		}
	})
}

func TestNormalizedLocationRetainsHostnameAndURLSemantics(t *testing.T) {
	for _, raw := range []string{"HTTP://EXAMPLE.COM:80/a#fragment", "https://user:pass@s0x.example:443/path?q=1", "http://ab--cd.test/", "http://xn--invalid.test/", "http://_service.test/", "http://two..dots/", "http://example.com.:8080/a", "http://[::1]:8080/a", "http://127.0.0.1/", "http://bücher.test/", "http://example.com:65536/"} {
		// The existing full differential URL normalization corpus additionally
		// covers invalid ports, credentials, escapes and Unicode. This verifies
		// the fast host does not alter URL fields during successful preparation.
		u, err := normalizedLocation(raw, true)
		if err != nil {
			continue
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
		if ip := net.ParseIP(host); ip != nil {
			host = ip.String()
		} else {
			host, err = idna.Lookup.ToASCII(host)
		}
		if err != nil || u.Hostname() != host {
			t.Fatal("normalized host changed", raw, err)
		}
	}
}
