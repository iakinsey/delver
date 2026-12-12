package protection

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

var diagnosticURL = regexp.MustCompile(`(?i)(?:https?|socks5h?)://[^\s<>"'\x00]+`)
var diagnosticSecret = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:password|passwd|secret|token|api[_-]?key)[a-z0-9_-]*)\s*[:=]\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;&)]+)`)
var diagnosticHeader = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|cookie|set-cookie)\s*[:=][^\r\n]+`)

// FailureCause retains bounded diagnostic metadata, not response content.
// Remove locations denied by the current policy before persisting a failure.
func (p *Policy) FailureCause(text string) string {
	if text == "" {
		return "delivery failed"
	}
	// Bound inspection as well as the retained diagnostic. Errors are metadata;
	// arbitrary custom error strings cannot force an unbounded policy scan.
	if len(text) > 8192 {
		text = text[:8192]
	}
	if References(text, func(uri string) bool {
		if _, err := NormalizeDestination(uri); err != nil {
			return false
		}
		return p.Check(uri) != nil
	}) {
		return "delivery failed (restricted diagnostic removed)"
	}
	text = diagnosticURL.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "[redacted URL]"
		}
		u.User = nil
		q := u.Query()
		for k := range q {
			key := strings.ToLower(k)
			if strings.Contains(key, "password") || strings.Contains(key, "secret") || strings.Contains(key, "token") || key == "api_key" || key == "apikey" {
				q.Set(k, "[redacted]")
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	})
	text = diagnosticHeader.ReplaceAllString(text, "$1=[redacted]")
	text = diagnosticSecret.ReplaceAllString(text, "$1=[redacted]")
	text = strings.ToValidUTF8(text, "�")
	if len(text) > 1024 {
		text = text[:1024]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}
