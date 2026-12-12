package originfrontier

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Real retained receipts, with unique and repeated-edge mutation sequences.
// Preparation runs against read-only snapshots and an uncommitted batch: no
// destination requests or logical frontier changes are possible.
func BenchmarkNativeCapturedAccountingReadMemo(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("closed isolated layout/current policy required")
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
	type cohort struct {
		store  *SpineStore
		view   *spineView
		rows   []report.URLReceipt
		counts []byte
	}
	var cohorts []cohort
	for node, shard := range layout.Shards {
		budget := int64(layout.CacheMiB/len(layout.Shards)) << 20
		db, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: budget * 3 / 4, MemTableSize: uint64(budget / 4), MemTableStopWritesThreshold: 2})
		if err != nil {
			b.Fatal(err)
		}
		store := &SpineStore{db: db, policy: policy, buckets: map[int]bool{}}
		for _, bucket := range layout.Buckets(node) {
			store.buckets[bucket] = true
		}
		view := &spineView{reader: newSpineReadView(db.NewSnapshot(), &store.readDetails)}
		raw, closer, err := db.Get(nativeURLTotalsKey)
		if err != nil {
			b.Fatal(err)
		}
		before := bytes.Clone(raw)
		closer.Close()
		c := cohort{store: store, view: view, counts: before}
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
		if err != nil {
			b.Fatal(err)
		}
		for it.First(); it.Valid() && len(c.rows) < 32768; it.Next() {
			var receipt nativeURLReceipt
			if err = json.Unmarshal(it.Value(), &receipt); err != nil {
				b.Fatal(err)
			}
			if err = policy.Check(site.HTTPURL(receipt.Host)); errors.Is(err, protection.ErrBlocked) {
				continue
			} else if err != nil {
				b.Fatal(err)
			}
			if receipt.URI != "" {
				if err = policy.Check(receipt.URI); errors.Is(err, protection.ErrBlocked) {
					continue
				} else if err != nil {
					b.Fatal(err)
				}
			}
			if len(it.Key()) != 33 || !store.buckets[readyBucket(site.Key(receipt.Host), 4096)] {
				b.Fatal("invalid captured ownership")
			}
			row := report.URLReceipt{Host: receipt.Host, Visited: receipt.Responded}
			copy(row.Key[:], it.Key()[1:])
			c.rows = append(c.rows, row)
		}
		if err = it.Error(); err != nil {
			b.Fatal(err)
		}
		it.Close()
		if len(c.rows) < 1024 {
			b.Fatal("insufficient captured cohort")
		}
		cohorts = append(cohorts, c)
		b.Cleanup(func() {
			raw, closer, err := db.Get(nativeURLTotalsKey)
			if err != nil {
				b.Error(err)
			} else {
				if !bytes.Equal(before, raw) {
					b.Error("read-only source changed")
				}
				closer.Close()
			}
			view.reader.release()
			db.Close()
		})
		b.Logf("shard=%d actual_receipt_cohort=%d", node, len(c.rows))
	}
	for _, copies := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("copies-%d", copies), func(b *testing.B) {
			beforeCPU := capturedHistoryCPU(b)
			var reads int64
			for _, c := range cohorts {
				reads -= c.store.readDetails.prefix['U'].count.Load()
			}
			b.ReportAllocs()
			b.ResetTimer()
			for turn := 0; turn < b.N; turn++ {
				c := &cohorts[turn%len(cohorts)]
				unique := 128 / copies
				start := (turn / len(cohorts) * unique) % (len(c.rows) - unique + 1)
				observations := make([]nativeURLObservation, 128)
				for i := range observations {
					observations[i] = nativeURLObservation{Legacy: &c.rows[start+i%unique]}
				}
				view := *c.view
				view.accountingWrites = nil
				batch := c.store.db.NewBatch()
				err := c.store.prepareURLObservationsAt(&view, batch, observations, 0, nil)
				if err != nil || !batch.Empty() {
					batch.Close()
					b.Fatal("preparation changed known receipts", err)
				}
				batch.Close()
			}
			b.StopTimer()
			b.ReportMetric(float64(capturedHistoryCPU(b)-beforeCPU)/float64(b.N), "cpu-ns/op")
			for _, c := range cohorts {
				reads += c.store.readDetails.prefix['U'].count.Load()
			}
			b.ReportMetric(float64(reads)/float64(b.N), "receipt-reads/op")
		})
	}
}
