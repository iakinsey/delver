package protection

import (
	"strings"
	"testing"
)

func TestMatcherShortlistPreservesNormalization(t *testing.T) {
	fast := NewMatcher(nil, []Target{{Site: "blocked.test"}})
	reference := NewMatcher(nil, []Target{{Site: "blocked.test"}})
	reference.asciiHosts = nil
	corpus := []string{"https://allowed.test/", "http://BLOCKED.TEST./path", "https://sub.blocked.test:443/", "https://user:password@blocked.test/", "https://blocked.test@allowed.test/", "https://ｂｌｏｃｋｅｄ.test/", "http://%62locked.test/", "https://xn--bcher-kva.blocked.test/", "https://allowed.test/?u=blocked.test", "https://allowed.test/\\blocked.test", "https://[::1]/", "not a URL", "http://blocked。test/"}
	for _, raw := range corpus {
		if fast.Matches(raw) != reference.Matches(raw) {
			t.Fatal("shortlist changed matching", raw)
		}
	}
	for _, host := range []string{"xn--bcher-kva.test", "127.0.0.1", "::1", "ｂｌｏｃｋｅｄ.test"} {
		if m := NewMatcher(nil, []Target{{Site: host}}); m.asciiHosts != nil {
			t.Fatal("uncertain target shortcut", host)
		}
	}
}
func FuzzMatcherShortlistMatchesReference(f *testing.F) {
	for _, s := range []string{"https://blocked.test/", "http://allowed.test/", "http://ｂｌｏｃｋｅｄ.test/", "http://%62locked.test/", "https://xn--bcher-kva.blocked.test/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 4096 {
			return
		}
		fast := NewMatcher(nil, []Target{{Site: "blocked.test"}})
		reference := NewMatcher(nil, []Target{{Site: "blocked.test"}})
		reference.asciiHosts = nil
		if fast.Matches(raw) != reference.Matches(raw) {
			t.Fatal("shortlist changed matching", strings.ToValidUTF8(raw, "?"))
		}
	})
}

func TestMatcherAuthorityPrefilterPreservesEncodedAndDiagnosticPaths(t *testing.T) {
	fast := NewMatcher(nil, []Target{{Site: "blocked.test"}, {Site: "second.test"}})
	reference := NewMatcher(nil, []Target{{Site: "blocked.test"}, {Site: "second.test"}})
	reference.asciiHosts = nil
	for _, authority := range []string{
		"safe.test", "blocked.test", "SUB.BLOCKED.TEST.", "second.test",
		"safe.test:443", "blocked.test:443", "safe.test@blocked.test",
		"blocked.test@safe.test", "ｂｌｏｃｋｅｄ.test", "%62locked.test",
		"blocked。test", "blocked.test\\safe.test", "[::1]", "",
	} {
		for _, scheme := range []string{"http://", "https://", "HTTPS://"} {
			for _, suffix := range []string{"/", "/%2fblocked.test", "/雪?q=é", "/?next=https://blocked.test/", "?blocked.test", "#blocked.test", "/\\blocked.test", "/\x00", "/" + strings.Repeat("long-path/", 1000)} {
				raw := scheme + authority + suffix
				if got, want := fast.Matches(raw), reference.Matches(raw); got != want {
					t.Fatalf("authority prefilter changed matching: authority=%q scheme=%q suffix bytes=%d: %t != %t", authority, scheme, len(suffix), got, want)
				}
			}
		}
	}
}
