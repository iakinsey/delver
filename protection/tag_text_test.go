package protection

import (
	"fmt"
	"strings"
	"testing"
)

func FuzzTagTextMatchesExistingReplacement(f *testing.F) {
	for _, s := range []string{"plain text", "<p>synthetic</p>marker", "<unfinished", "<<broken>text", "<a\n>value<", "<\xff>\xfe", "<<<", "<>", "<<>>"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<20 {
			return
		}
		if got, want := stripTagText(s), legacyTagPattern.ReplaceAllString(s, " "); got != want {
			t.Fatalf("tag normalization differs: %q => %q vs %q", s, got, want)
		}
	})
}
func BenchmarkTagText(b *testing.B) {
	for _, size := range []int{8192, 131072, 262144} {
		text := strings.Repeat("<section><p>Controlled ordinary fixture material 12345.</p></section>", size/68+1)
		for _, kind := range []string{"existing", "candidate"} {
			b.Run(kind+"/"+fmt.Sprint(size), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if kind == "existing" {
						_ = legacyTagPattern.ReplaceAllString(text, " ")
					} else {
						_ = stripTagText(text)
					}
				}
			})
		}
	}
}
