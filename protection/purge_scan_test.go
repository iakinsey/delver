package protection

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func assertSanitizeParity(t testing.TB, raw []byte) {
	t.Helper()
	for _, match := range []func(string) bool{
		func(s string) bool { return strings.Contains(s, "blocked.test") },
		func(s string) bool { return s == "https://127.0.0.1" || s == "https://[::1]" },
		func(s string) bool { return s == "message" || s == "secret" },
	} {
		want, wc, we := sanitizeJSONDecoded(raw, match)
		got, gc, ge := SanitizeJSON(raw, match)
		if wc != gc || (we == nil) != (ge == nil) || !bytes.Equal(want, got) {
			t.Fatalf("sanitizer parity failed: changed %v/%v error %v/%v", wc, gc, we, ge)
		}
	}
}

func TestSanitizeJSONScanParity(t *testing.T) {
	for _, raw := range []string{
		`{"uri":"https://safe.test/","evidence":[18446744073709551615,null,1.2,true],"message":"safe"}`,
		`{"uri":"https://blocked.test/","features":{"title":"synthetic"}}`,
		`{"uri":"https://blocked.test/","uri":"https://safe.test/"}`,
		`{"u\u0072i":"https:\/\/blocked.test/","nested":["safe","blocked.test","127.0.0.1","::1"]}`,
		`{"message_type":"synthetic","message":{"error":"failure at https://blocked.test/path)."}}`,
		`{"key with https://blocked.test/path":"retained unless a key itself matches","secret":true}`,
		`{"escaped":"quote\" backslash\\ unicode\ud83d\ude00","array":[null,{"x":"safe"}]}`,
		`["http://safe.test/", "https://blocked.test/",{"message":null}]`,
		`null`, `true`, `123`, `"secret"`, ``, `{`, `{"safe":1} trailing`,
		"{\"x\":\"\xff\"}",
	} {
		assertSanitizeParity(t, []byte(raw))
	}
}

func FuzzSanitizeJSONScanParity(f *testing.F) {
	for _, raw := range []string{`{"uri":"https://safe.test","n":18446744073709551615}`, `{"uri":"http://blocked.test/"}`, `{"message":[null,"a\\\"b"]}`, `null`, `{"x":"\ud800"}`} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 1<<20 {
			return
		}
		assertSanitizeParity(t, raw)
	})
}

// Optional private captured records stay outside Git. Synthetic data keeps
// this benchmark individually runnable without an external fixture.
func BenchmarkSanitizeJSONScan(b *testing.B) {
	benchmarkSanitizeJSON(b, false)
}

// Exercise the real domain policy as well as the synthetic substring predicate.
// The optional private record input and positive-match modes are shared, so
// isolated comparisons can attribute matcher cost on the same saved metadata.
func BenchmarkSanitizeJSONMatcher(b *testing.B) {
	benchmarkSanitizeJSON(b, true)
}

func benchmarkSanitizeJSON(b *testing.B, policyMatcher bool) {
	var records [][]byte
	if path := os.Getenv("DELVER_SANITIZE_RECORDS"); path != "" {
		file, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		defer file.Close()
		scan := bufio.NewScanner(file)
		scan.Buffer(make([]byte, 64<<10), 1<<20)
		for scan.Scan() && len(records) < 128 {
			records = append(records, bytes.Clone(scan.Bytes()))
		}
		if err := scan.Err(); err != nil || len(records) == 0 {
			b.Fatal("captured metadata unavailable", err)
		}
	} else {
		numbers := make([]uint64, 1024)
		for i := range numbers {
			numbers[i] = uint64(i)*17777777777777 + 1<<53
		}
		for i := 0; i < 32; i++ {
			raw, err := json.Marshal(map[string]interface{}{"uri": fmt.Sprintf("https://safe.test/%d", i), "title": "Synthetic metadata", "fingerprints": numbers, "related": []string{"https://safe.test/", "safe.test"}})
			if err != nil {
				b.Fatal(err)
			}
			records = append(records, raw)
		}
	}
	mode := os.Getenv("DELVER_SANITIZE_WORKLOAD")
	if mode == "" {
		mode = "unchanged"
	}
	if mode != "unchanged" && mode != "whole-record" && mode != "embedded" {
		b.Fatal("unsupported sanitizer workload")
	}
	if mode != "unchanged" {
		for i, raw := range records {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(raw, &object); err != nil {
				b.Fatal(err)
			}
			if mode == "whole-record" {
				object["uri"] = json.RawMessage(`"https://purge-positive.test/"`)
			} else {
				object["diagnostic"] = json.RawMessage(`"Controlled diagnostic at https://purge-positive.test/record"`)
			}
			records[i], _ = json.Marshal(object)
		}
	}
	match := func(s string) bool { return strings.Contains(s, "purge-positive.test") }
	if policyMatcher {
		match = NewMatcher(nil, []Target{{Site: "purge-positive.test"}}).Matches
	}
	for _, name := range []string{"decoded", "scan"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				raw := records[i%len(records)]
				fn := sanitizeJSONDecoded
				if name == "scan" {
					fn = SanitizeJSON
				}
				if _, changed, err := fn(raw, match); changed != (mode != "unchanged") || err != nil {
					b.Fatal(changed, err)
				}
			}
		})
	}
}
