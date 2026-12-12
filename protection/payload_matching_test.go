package protection

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func legacySanitizePayload(raw json.RawMessage, index *policyIndex) (json.RawMessage, error) {
	match := func(uri string) bool {
		if _, err := NormalizeDestination(uri); err != nil {
			return false
		}
		return len(matchIndex(uri, index)) > 0
	}
	clean, _, err := SanitizeJSON(raw, match)
	return clean, err
}

func FuzzPayloadMatchingPreservesSanitization(f *testing.F) {
	for _, raw := range []string{`{"uri":"https://safe.test/","features":{"url":["http://blocked.test/a","http://safe.test/a"],"hash":9007199254740993}}`, `{"uri":"http://user:pass@blocked.test/"}`, `{"text":"https://safe.test/ and http://blocked.test/a"}`, `{"HTTP://blocked.test/":1}`, `{"uri":"http://bad host/","features":{"url":["http://bücher.test/a"]}}`, `null`, `[]`, `invalid`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 64<<10 {
			return
		}
		p := &Policy{}
		index := normalizationPolicyIndex()
		p.current.Store(index)
		got, eg := p.SanitizePayload([]byte(raw))
		want, ew := legacySanitizePayload([]byte(raw), index)
		if (eg == nil) != (ew == nil) || !bytes.Equal(got, want) {
			t.Fatalf("sanitization diverged; input bytes=%d", len(raw))
		}
	})
}

func TestPayloadMatcherDoesNotReusePreviousPolicy(t *testing.T) {
	p := &Policy{}
	p.current.Store(normalizationPolicyIndex())
	raw := []byte(`{"uri":"http://later.test/","counter":9007199254740993}`)
	if got, err := p.SanitizePayload(raw); err != nil || !bytes.Equal(got, raw) {
		t.Fatal("allowed payload changed", err)
	}
	index := normalizationPolicyIndex()
	index.domains["later.test"] = []string{"new-list"}
	p.current.Store(index)
	if got, err := p.SanitizePayload(raw); err != nil || got != nil {
		t.Fatal("cached allowance survived changed policy", err)
	}
}

func TestPayloadMatcherBoundedCachePreservesAllDestinations(t *testing.T) {
	index := normalizationPolicyIndex()
	match := payloadDestinationMatcher(index)
	for i := 0; i < 800; i++ {
		uri := fmt.Sprintf("https://safe%d.test/%s", i, strings.Repeat("p", 512))
		if match(uri) {
			t.Fatal("allowed URL blocked")
		}
	}
	for _, raw := range matcherNormalizationCases() {
		want := false
		if _, err := NormalizeDestination(raw); err == nil {
			want = len(matchIndex(raw, index)) > 0
		}
		if match(raw) != want {
			t.Fatal("cache saturation changed destination matching")
		}
	}
}

func BenchmarkPayloadMatching(b *testing.B) {
	for _, kind := range []string{"repeated", "unique"} {
		urls := make([]string, 576)
		for i := range urls {
			n := i
			if kind == "repeated" {
				n = i % 144
			}
			urls[i] = fmt.Sprintf("https://fixture%d.test/page", n)
		}
		raw, _ := json.Marshal(map[string]interface{}{"uri": "https://safe.test/", "features": map[string]interface{}{"url": urls, "counter": uint64(9007199254740993)}})
		for _, mode := range []string{"baseline", "candidate"} {
			b.Run(kind+"/"+mode, func(b *testing.B) {
				p := &Policy{}
				index := normalizationPolicyIndex()
				p.current.Store(index)
				want, _ := legacySanitizePayload(raw, index)
				got, _ := p.SanitizePayload(raw)
				if !bytes.Equal(got, want) {
					b.Fatal("sanitization differs")
				}
				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var err error
					if mode == "baseline" {
						_, err = legacySanitizePayload(raw, index)
					} else {
						_, err = p.SanitizePayload(raw)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
