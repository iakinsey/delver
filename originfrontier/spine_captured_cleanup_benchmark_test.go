package originfrontier

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

// This measures bounded, read-only no-match cleanup on a closed actual-data
// capture. Both paths visit 128 receipts per page. Their key orders differ;
// this is a storage-access screen, not an identical-identity replay or RPS test.
func BenchmarkNativeCapturedCleanupOrder(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("DELVER_NATIVE_HISTORY_LAYOUT and DELVER_NATIVE_HISTORY_POLICY must identify a closed isolated metadata capture")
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
	ctx, selector, err := withNativeAccountingTargets(context.Background(), nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	p := policy.RecoveryPolicy()
	selector.active, err = newNativeAccountingSelector(p.Entries, p.Targets)
	if err != nil {
		b.Fatal(err)
	}
	selector.fence = policy.WriteFence()
	var backends []*SpinePageBackend
	for node, shard := range layout.Shards {
		db, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.CacheMiB/len(layout.Shards)) << 18})
		if err != nil {
			b.Fatal(err)
		}
		store := &SpineStore{db: db, policy: policy}
		view := &spineView{reader: newSpineReadView(db.NewSnapshot())}
		store.view.Store(view)
		before, closer, err := db.Get(nativeURLTotalsKey)
		if err != nil {
			b.Fatal(err)
		}
		before = bytes.Clone(before)
		closer.Close()
		m := db.Metrics()
		b.Logf("shard=%d read-amplification=%d tables-per-level=%v", node, m.ReadAmp(), func() []int64 {
			n := make([]int64, len(m.Levels))
			for i, l := range m.Levels {
				n[i] = l.TablesCount
			}
			return n
		}())
		b.Cleanup(func() {
			after, closer, err := db.Get(nativeURLTotalsKey)
			if err != nil {
				b.Error(err)
			} else {
				if !bytes.Equal(before, after) {
					b.Error("read-only cleanup changed native accounting")
				}
				closer.Close()
			}
			view.reader.release()
			if err := db.Close(); err != nil {
				b.Error(err)
			}
		})
		backends = append(backends, &SpinePageBackend{Store: store})
	}
	for pair := 1; pair <= 5; pair++ {
		for _, mode := range []struct {
			name       string
			sequential bool
		}{{"insertion-index", false}, {"sequential-receipts", true}, {"unchanged-control", false}} {
			b.Run(fmt.Sprintf("pair-%d/%s", pair, mode.name), func(b *testing.B) {
				ids := make([]uint64, len(backends))
				keys := make([][]byte, len(backends))
				misses := int64(0)
				for _, backend := range backends {
					misses -= backend.Store.db.Metrics().BlockCache.Misses
				}
				cpuStart := capturedHistoryCPU(b)
				var samples []time.Duration
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					node := i % len(backends)
					at := time.Now()
					var n int
					var done bool
					var err error
					if mode.sequential {
						keys[node], n, done, err = backends[node].cleanupURLAccountingByKey(ctx, keys[node], func(string) bool { return false }, false)
					} else {
						ids[node], n, done, err = backends[node].CleanupURLAccounting(ctx, ids[node], func(string) bool { return false }, false)
					}
					samples = append(samples, time.Since(at))
					if err != nil || n != 128 || done {
						b.Fatal("insufficient or invalid captured cleanup page", n, done, err)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(capturedHistoryCPU(b)-cpuStart)/float64(b.N), "cpu-ns/op")
				for _, backend := range backends {
					misses += backend.Store.db.Metrics().BlockCache.Misses
				}
				b.ReportMetric(float64(misses)/float64(b.N), "cache-misses/op")
				b.ReportMetric(128, "receipts/op")
				slices.Sort(samples)
				for _, percentile := range []int{50, 95, 99} {
					index := (len(samples)*percentile+99)/100 - 1
					b.ReportMetric(float64(samples[index])/float64(time.Millisecond), fmt.Sprintf("p%d-ms/op", percentile))
				}
			})
		}
	}
}
