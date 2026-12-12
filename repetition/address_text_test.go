package repetition

import (
	"fmt"
	"github.com/iakinsey/delver/site"
	"strings"
	"testing"
)

func legacyProfileAddresses(text string, hosts map[string]bool) string {
	return addresses.ReplaceAllStringFunc(text, func(v string) string {
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || hosts[site.Key(strings.TrimSuffix(v, "."))] {
			return " address "
		}
		return v
	})
}
func FuzzAddressPrecheckPreservesMatches(f *testing.F) {
	for _, s := range []string{"ordinary text. More text", "12345. material", "foo.example.com test", "http://localhost/path", "https://a.test/ x", "a.Σβ", "HTTP://LOCALHOST/", "a.\xff", "a.界", "plain body"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<20 {
			return
		}
		hosts := map[string]bool{"example.com": true, "a.test": true}
		if got, want := replaceProfileAddresses(s, hosts), legacyProfileAddresses(s, hosts); got != want {
			t.Fatalf("address replacement differs: %q => %q vs %q", s, got, want)
		}
	})
}
func BenchmarkAddressPrecheck(b *testing.B) {
	for _, size := range []int{8192, 131072, 262144} {
		text := strings.Repeat("Controlled ordinary fixture material 12345. ", size/44+1)
		hosts := map[string]bool{"fixture.invalid": true}
		for _, kind := range []string{"existing", "candidate"} {
			b.Run(kind+"/"+fmt.Sprint(size), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if kind == "existing" {
						_ = legacyProfileAddresses(text, hosts)
					} else {
						_ = replaceProfileAddresses(text, hosts)
					}
				}
			})
		}
	}
}

func TestAddressScannerMatchesLegacyOnBoundaryCases(t *testing.T) {
	hosts := map[string]bool{"example.com": true, "a.test": true, "a.x": true}
	for _, s := range []string{"xhttp://localhost/a", "xhttpſ://a.test/a", "HTTPſ://a.test/a", "www.http://a.test/", "a.x--...---", "---a.x", "http://a.test/a\vmore", "https://a.test/a\u2003more", "a.Σβ", "a.\xff", "a.Ⅳ", "x\x00https://a.test/", "http://", "http://\n", "xhttps://\f", "a...b---http://a.test"} {
		if got, want := replaceProfileAddresses(s, hosts), legacyProfileAddresses(s, hosts); got != want {
			t.Fatalf("scanner differs: %q => %q vs %q", s, got, want)
		}
	}
}

func BenchmarkAddressNormalization(b *testing.B) {
	hosts := map[string]bool{"fixture.example": true}
	for name, line := range map[string]string{"domains": "Controlled fixture material fixture.example 12345. ", "urls": "Controlled https://fixture.example/path?p=12345 material ", "unicode": "Material Δοκιμή.κείμενο δοκιμή https://fixture.example/界 ", "unknown": "Independent unknown.example material 12345. "} {
		text := strings.Repeat(line, 262144/len(line)+1)
		if replaceProfileAddresses(text, hosts) != legacyProfileAddresses(text, hosts) {
			b.Fatal("normalization changed")
		}
		for _, mode := range []string{"baseline", "candidate"} {
			b.Run(name+"/"+mode, func(b *testing.B) {
				b.SetBytes(int64(len(text)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if mode == "baseline" {
						if hasAddressCandidate(text) {
							_ = legacyProfileAddresses(text, hosts)
						}
					} else {
						_ = replaceProfileAddresses(text, hosts)
					}
				}
			})
		}
	}
}
