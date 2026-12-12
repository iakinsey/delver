package originfrontier

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

// Full captured ledger, read-only and offline. This measures a negative proof,
// not deletion or RPS. A positive result explicitly requires the ordinary scan.
func BenchmarkNativeCapturedReceiptAbsence(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("closed capture layout/current policy required")
	}
	layout, err := ReadLayout(layoutPath)
	if err != nil {
		b.Fatal(err)
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	p := policy.RecoveryPolicy()
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}}}
	selector, err := newNativeAccountingSelector(p.Entries, p.Targets)
	if err != nil {
		b.Fatal(err)
	}
	if err = q.prepareAccountingSelector(selector); err != nil {
		b.Fatal(err)
	}
	var backends []*SpinePageBackend
	for _, shard := range layout.Shards {
		db, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.CacheMiB/len(layout.Shards)) << 18})
		if err != nil {
			b.Fatal(err)
		}
		store := &SpineStore{db: db, policy: policy}
		view := &spineView{reader: newSpineReadView(db.NewSnapshot())}
		store.view.Store(view)
		raw, closer, err := db.Get(nativeURLTotalsKey)
		if err != nil {
			b.Fatal(err)
		}
		before := bytes.Clone(raw)
		closer.Close()
		counts, err := decodeNativeURLCounts(before)
		if err != nil {
			b.Fatal(err)
		}
		b.Logf("source_receipts=%d source_responded=%d", counts.Known, counts.Visited)
		b.Cleanup(func() {
			raw, closer, err := db.Get(nativeURLTotalsKey)
			if err != nil {
				b.Error(err)
			} else {
				if !bytes.Equal(raw, before) {
					b.Error("source accounting changed")
				}
				closer.Close()
			}
			view.reader.release()
			db.Close()
		})
		backends = append(backends, &SpinePageBackend{Store: store})
	}
	for pair := 0; pair < 5; pair++ {
		b.Run(string(rune('A'+pair)), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				var examined int64
				positive := 0
				for _, backend := range backends {
					maybe, err := backend.receiptsMayMatch(context.Background(), selector, func(n int64) { examined += n })
					if err != nil {
						b.Fatal(err)
					}
					if maybe {
						positive++
					}
				}
				b.ReportMetric(float64(examined), "index-rows/op")
				b.ReportMetric(float64(positive), "full-scans-required/op")
			}
		})
	}
}
