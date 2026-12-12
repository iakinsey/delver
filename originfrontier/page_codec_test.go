package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"math"
	"path/filepath"
	"reflect"
	"testing"
)

func codecWork() []Work {
	return []Work{{ID: math.MaxUint64, URL: "http://fixture.test/a?x=雪", Origin: "http://fixture.test", Site: "fixture.test", Source: "http://source.test/", Scope: "scope", Depth: 42, Hops: 3, Repeated: true, MessageID: "delivery", RequestID: "request", Extra: `{"integer":9007199254740993}`, LastError: "error", ReadyAt: math.MinInt64, QueuedAt: math.MaxInt64, State: -2, QueueAttempts: 7}, {}}
}
func TestPageCodecRoundTrip(t *testing.T) {
	work := codecWork()
	for _, legacy := range []bool{false, true} {
		var raw []byte
		var err error
		if legacy {
			raw, err = json.Marshal(work)
		} else {
			raw, err = encodePage(work)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodePage(raw)
		if err != nil || !reflect.DeepEqual(got, work) {
			t.Fatal(got, err)
		}
	}
}
func TestPageCodecRejectsMalformed(t *testing.T) {
	raw, err := encodePage(codecWork())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(raw); i++ {
		if _, err := decodePage(raw[:i]); err == nil {
			t.Fatalf("accepted truncation %d", i)
		}
	}
	for _, data := range [][]byte{append(append([]byte(nil), raw...), 0), []byte("DPG1\x81\x01\x01"), []byte("DPG1\x01\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"), []byte("[]"), bytes.Repeat([]byte("x"), maximumPageEventBytes+1)} {
		if _, err := decodePage(data); err == nil {
			t.Fatal("accepted malformed page")
		}
	}
}
func TestPageCodecLegacyReplay(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	store, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "pages.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	work := codecWork()[:1]
	work[0].Source = ""
	work[0].Scope = ""
	work[0].ReadyAt = 0
	work[0].State = 0
	old, err := json.Marshal(work)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(old)
	err = store.transact(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec("INSERT INTO page_events(identity,digest,payload) VALUES(?,?,?)", "legacy", digest[:], old)
		if e != nil {
			return e
		}
		_, e = tx.Exec("UPDATE page_totals SET pending=1")
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Append(ctx, "legacy", work)
	if err != nil || got.Sequence != 1 {
		t.Fatal(got, err)
	}
	work[0].Depth++
	if _, err = store.Append(ctx, "legacy", work); err == nil {
		t.Fatal("changed legacy replay accepted")
	}
}
func FuzzPageCodec(f *testing.F) {
	raw, _ := encodePage(codecWork())
	f.Add(raw)
	old, _ := json.Marshal(codecWork())
	f.Add(old)
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, err := decodePage(raw)
		if err != nil {
			return
		}
		encoded, err := encodePage(got)
		if err != nil {
			return
		}
		again, err := decodePage(encoded)
		if err != nil || !reflect.DeepEqual(got, again) {
			t.Fatal("codec changed work", err)
		}
	})
}
func BenchmarkPageCodec(b *testing.B) {
	work := make([]Work, 128)
	for i := range work {
		work[i] = codecWork()[0]
		work[i].ID = uint64(i)
	}
	for _, mode := range []string{"json", "compact"} {
		b.Run(mode, func(b *testing.B) {
			var raw []byte
			if mode == "json" {
				raw, _ = json.Marshal(work)
			} else {
				raw, _ = encodePage(work)
			}
			b.ReportMetric(float64(len(raw)), "bytes/page")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if mode == "json" {
					var got []Work
					if err := json.Unmarshal(raw, &got); err != nil {
						b.Fatal(err)
					}
				} else {
					if _, err := decodePage(raw); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func TestPageCodecPreservesLargeLegacyRecord(t *testing.T) {
	work := codecWork()[:1]
	// A value close to the former JSON byte limit must remain rewritable.
	work[0].Extra = string(bytes.Repeat([]byte("x"), maximumPageEventBytes-1024))
	legacy, err := json.Marshal(work)
	if err != nil || len(legacy) > maximumPageEventBytes {
		t.Fatal(len(legacy), err)
	}
	got, err := decodePage(legacy)
	if err != nil {
		t.Fatal(err)
	}
	compact, err := encodePage(got)
	if err != nil {
		t.Fatal(err)
	}
	after, err := decodePage(compact)
	if err != nil || !reflect.DeepEqual(work, after) {
		t.Fatal("large legacy state changed", err)
	}
}
