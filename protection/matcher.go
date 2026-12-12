package protection

import (
	"net"
	"strings"
)

// Matcher compiles lists once; work per candidate depends on hostname length,
// rather than on the number of subscribed entries.
type Matcher struct {
	domains    map[string]bool
	urls       map[string]bool
	asciiHosts []string
}

func NewMatcher(entries []Entry, targets []Target) *Matcher {
	m := &Matcher{domains: map[string]bool{}, urls: map[string]bool{}}
	for _, e := range entries {
		if e.Domain {
			m.domains[e.Value] = true
		} else {
			m.urls[e.Value] = true
		}
	}
	for _, t := range targets {
		m.domains[t.Site] = true
	}
	// A small cleanup target set can reject an unrelated canonical ASCII
	// location without parsing it. Uncertain encodings always use the full
	// normalizer; this is a negative prefilter, never an authorization cache.
	if len(m.urls) == 0 && len(m.domains) > 0 && len(m.domains) <= 8 {
		for host := range m.domains {
			if !plainASCIIHostname(host) || net.ParseIP(host) != nil || strings.Contains(host, "xn--") {
				m.asciiHosts = nil
				return m
			}
			m.asciiHosts = append(m.asciiHosts, host)
		}
	}
	return m
}
func (m *Matcher) MatchesDomain(host string) bool {
	for h := strings.TrimSuffix(strings.ToLower(host), "."); h != ""; {
		if m.domains[h] {
			return true
		}
		n := strings.IndexByte(h, '.')
		if n < 0 {
			break
		}
		h = h[n+1:]
	}
	return false
}
func (m *Matcher) Matches(raw string) bool {
	// Saved metadata includes field names and hashed fingerprints. They cannot
	// be HTTP destinations; reject them before allocating a URL parse.
	raw = strings.TrimSpace(raw)
	if len(raw) < 7 || !(strings.EqualFold(raw[:7], "http://") || len(raw) >= 8 && strings.EqualFold(raw[:8], "https://")) {
		return false
	}
	if m.asciiHosts != nil && unrelatedASCIIHost(raw, m.asciiHosts) {
		return false
	}
	u, e := normalizedLocation(raw, true)
	if e != nil {
		return false
	}
	if len(m.urls) > 0 && m.urls[u.String()] {
		return true
	}
	return m.MatchesDomain(u.Hostname())
}

// Percent-encoded hosts, A-labels, Unicode, and escape-bearing strings may
// normalize to a different spelling. Never reject those using a substring test.
func unrelatedASCIIHost(raw string, hosts []string) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 128 || raw[i] == '%' || raw[i] == '\\' {
			return false
		}
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "xn--") {
		return false
	}
	for _, host := range hosts {
		if strings.Contains(lower, host) {
			return false
		}
	}
	return true
}
