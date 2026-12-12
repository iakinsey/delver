package protection

import (
	"strings"
	"testing"
)

func FuzzLiteralReferenceParity(f *testing.F) {
	for _, s := range []string{"http://safe.test/", "https://blocked.test/path).", "failure: https://blocked.test/a", "http://", "http://.", "http://safe.test/?next=http://blocked.test/a", "http://safe.test/\vhttps://blocked.test/", "https://safe.test/\\bad", "https://safe.test/\u0085"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<20 {
			return
		}
		for _, match := range []func(string) bool{
			func(s string) bool { return s == "http://" || s == "https://blocked.test/path" },
			func(s string) bool { return strings.Contains(s, "blocked.test") },
			func(s string) bool { return strings.HasPrefix(s, "https://blocked.test/") },
		} {
			want := match(s) || referencesLocations(s, s, match)
			if got := References(s, match); got != want {
				t.Fatal("literal-reference fast path changed matching")
			}
		}
	})
}
