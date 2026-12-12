package protection

import (
	"strings"
	"testing"
)

func TestReferencesChecksEveryDistinctDestination(t *testing.T) {
	m := NewMatcher([]Entry{{Value: "blocked.example", Domain: true}}, nil)
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"https://blocked.example/path", true},
		{"https://allowed.example/path", false},
		{"request failed: https://blocked.example/path after timeout", true},
		{"https://allowed.example/path https://blocked.example/", true},
		{"(https://blocked.example/path).", true},
		{"ordinary diagnostic metadata", false},
	} {
		if got := References(tt.text, m.Matches); got != tt.want {
			t.Fatalf("%q: %v", tt.text, got)
		}
	}
	calls := 0
	if References("https://allowed.example/path", func(string) bool { calls++; return false }) || calls != 1 {
		t.Fatal("literal URL normalized repeatedly", calls)
	}
}

func FuzzReferencesPreservesDestinationChecks(f *testing.F) {
	for _, s := range []string{"https://blocked.example/path", "error https://blocked.example/path). next", "https://allowed.example/ https://blocked.example/", "plain metadata", "http://s0x.example/\x00next"} {
		f.Add(s)
	}
	m := NewMatcher([]Entry{{Value: "blocked.example", Domain: true}}, nil)
	f.Fuzz(func(t *testing.T, s string) {
		want := m.Matches(s)
		if !want {
			for remaining := s; len(remaining) > 0; {
				at := locations.FindStringIndex(remaining)
				if at == nil {
					break
				}
				if m.Matches(strings.TrimRight(remaining[at[0]:at[1]], ".,);]")) {
					want = true
					break
				}
				remaining = remaining[at[1]:]
			}
		}
		if got := References(s, m.Matches); got != want {
			t.Fatal("diagnostic matching changed")
		}
	})
}

func BenchmarkReferencesLiteralDestination(b *testing.B) {
	m := NewMatcher([]Entry{{Value: "blocked.example", Domain: true}}, nil)
	value := "http://abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyzabcd.onion/path?value=123"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if References(value, m.Matches) {
			b.Fatal("unexpected match")
		}
	}
}

func TestReferencesDoesNotTreatHostnameCharactersAsEscapes(t *testing.T) {
	matcher := NewMatcher([]Entry{{Value: "s0x.example", Domain: true}}, nil)
	for _, value := range []string{
		"request failed: http://s0x.example/path after timeout",
		"request failed: https://s0x.example/path\tnext",
		"request failed: http://s0x.example/path\x00next",
		"request failed: http://allowed.example/ then http://s0x.example/",
	} {
		if !References(value, matcher.Matches) {
			t.Fatal("missed embedded destination", value)
		}
	}
}
