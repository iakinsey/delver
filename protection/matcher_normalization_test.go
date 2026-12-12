package protection

import (
	"fmt"
	"github.com/iakinsey/delver/site"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/idna"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func legacyMatcherNormalize(raw string, credentials bool) (string, error) {
	raw = strings.TrimSpace(raw)
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil && !credentials || u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("HTTP(S) URL without credentials required")
	}
	u.User = nil
	port := u.Port()
	if port != "" {
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("invalid URL port")
		}
	}
	rawHost := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	h := rawHost
	if ip := net.ParseIP(rawHost); ip != nil {
		h = ip.String()
	} else {
		h, e = idna.Lookup.ToASCII(rawHost)
	}
	if e != nil {
		return "", e
	}
	u.Host = h
	if strings.Contains(h, ":") {
		u.Host = "[" + h + "]"
	}
	if port != "" && !(u.Scheme == "http" && port == "80" || u.Scheme == "https" && port == "443") {
		u.Host = net.JoinHostPort(h, port)
	}
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}
func legacyMatcherLookup(m *Matcher, raw string) bool {
	normal, err := legacyMatcherNormalize(raw, true)
	if err != nil {
		return false
	}
	if m.urls[normal] {
		return true
	}
	u, _ := url.Parse(normal)
	return m.MatchesDomain(u.Hostname())
}
func matcherNormalizationCases() []string {
	return []string{
		"http://blocked.test/a", "http://s.blocked.test/a", "https://safe.test/?next=http://blocked.test/", "http://BLOCKED.test.:80/a#x", "http://user:pass@blocked.test/", "http://bücher.test/a", "http://xn--bcher-kva.test/a", "http://[2001:db8::1]:80/a", "http://[::1]:8080/a", "https://exact.test/path?x=1#fragment", "https://exact.test/path?x=2", "http://blocked.test:0/", "http://blocked.test:65536/", "http://blocked.test:notaport/", "http:blocked.test", "//blocked.test/", "ftp://blocked.test/", "HTTP://blocked.test/", "  http://blocked.test/  ", "identifier", "", "http://%zz.test/", "http://bad host/", "https://safe.test/雪?q=é", "http://blocked.test/\n", "http://bK.test/", "http://127.0.0.1/", "http://blocked.test@safe.test/", "http://safe.test@blocked.test/", "http://blocked.test\u3002/",
	}
}
func normalizationMatcher() *Matcher {
	return NewMatcher([]Entry{{Value: "blocked.test", Domain: true}, {Value: "xn--bcher-kva.test", Domain: true}, {Value: "2001:db8::1", Domain: true}, {Value: "https://exact.test/path?x=1"}}, nil)
}
func TestMatcherNormalizationMatchesOriginal(t *testing.T) {
	for _, raw := range matcherNormalizationCases() {
		for _, credentials := range []bool{false, true} {
			want, ew := legacyMatcherNormalize(raw, credentials)
			got, eg := normalizeURL(raw, credentials)
			require.Equal(t, ew != nil, eg != nil, raw)
			require.Equal(t, want, got, raw)
		}
		m := normalizationMatcher()
		require.Equal(t, legacyMatcherLookup(m, raw), m.Matches(raw), raw)
	}
}
func FuzzMatcherNormalizationMatchesOriginal(f *testing.F) {
	for _, raw := range matcherNormalizationCases() {
		f.Add(raw)
	}
	m := normalizationMatcher()
	f.Fuzz(func(t *testing.T, raw string) {
		require.Equal(t, legacyMatcherLookup(m, raw), m.Matches(raw), fmt.Sprintf("input length=%d", len(raw)))
	})
}
func BenchmarkMatcherNormalization(b *testing.B) {
	for _, mixed := range []bool{false, true} {
		m := normalizationMatcher()
		if !mixed {
			m.urls = map[string]bool{}
		}
		for _, legacy := range []bool{true, false} {
			b.Run(fmt.Sprintf("mixed=%v/legacy=%v", mixed, legacy), func(b *testing.B) {
				inputs := matcherNormalizationCases()
				b.ReportAllocs()
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					if legacy {
						legacyMatcherLookup(m, inputs[n%len(inputs)])
					} else {
						m.Matches(inputs[n%len(inputs)])
					}
				}
			})
		}
	}
}

func legacyPolicyIndexLookup(raw string, index *policyIndex) []string {
	normal, err := legacyMatcherNormalize(raw, true)
	if err != nil {
		return []string{"invalid URL"}
	}
	u, _ := url.Parse(normal)
	if id := index.quarantines[site.Key(u.Hostname())]; id != "" {
		return []string{id}
	}
	matches := append([]string{}, index.urls[normal]...)
	for h := u.Hostname(); h != ""; {
		matches = append(matches, index.domains[h]...)
		at := strings.IndexByte(h, '.')
		if at < 0 {
			break
		}
		h = h[at+1:]
	}
	return matches
}
func normalizationPolicyIndex() *policyIndex {
	return &policyIndex{domains: map[string][]string{"blocked.test": {"domain-rule"}, "xn--bcher-kva.test": {"idna-rule"}, "2001:db8::1": {"ip-rule"}}, urls: map[string][]string{"https://exact.test/path?x=1": {"url-rule"}}, quarantines: map[string]string{"quarantine.test": "incident"}}
}
func TestPolicyNormalizationMatchesOriginal(t *testing.T) {
	index := normalizationPolicyIndex()
	for _, raw := range append(matcherNormalizationCases(), "http://s.quarantine.test/page", "http://quarantine.test/page") {
		require.Equal(t, legacyPolicyIndexLookup(raw, index), matchIndex(raw, index), raw)
	}
}
func FuzzPolicyNormalizationMatchesOriginal(f *testing.F) {
	for _, raw := range append(matcherNormalizationCases(), "http://s.quarantine.test/page") {
		f.Add(raw)
	}
	index := normalizationPolicyIndex()
	f.Fuzz(func(t *testing.T, raw string) {
		require.Equal(t, legacyPolicyIndexLookup(raw, index), matchIndex(raw, index), fmt.Sprintf("input length=%d", len(raw)))
	})
}
func BenchmarkPolicyNormalization(b *testing.B) {
	inputs := matcherNormalizationCases()
	index := normalizationPolicyIndex()
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%v", legacy), func(b *testing.B) {
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				if legacy {
					legacyPolicyIndexLookup(inputs[n%len(inputs)], index)
				} else {
					matchIndex(inputs[n%len(inputs)], index)
				}
			}
		})
	}
}
func BenchmarkMetadataCleanupMatching(b *testing.B) {
	inputs := []string{"http://blocked.test/page", "https://safe.test/path?query=value", "http://user:pass@blocked.test/", "structure", "text_similarity", "gateway", "forwarded", "a0123456789012345678901234567890123456789012345678901234567890123", "sha256:synthetic", "signature", "retained_observations", "classified", "incoming", "outgoing", "1337", "https://exact.test/path?x=1"}
	m := normalizationMatcher()
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%v", legacy), func(b *testing.B) {
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				if legacy {
					legacyMatcherLookup(m, inputs[n%len(inputs)])
				} else {
					m.Matches(inputs[n%len(inputs)])
				}
			}
		})
	}
}
