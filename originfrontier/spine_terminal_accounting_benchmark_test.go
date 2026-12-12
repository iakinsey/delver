package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	radix "github.com/hashicorp/go-immutable-radix"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Component screen against actual captured, known-but-unvisited receipts.
// Nothing is committed: prepared bytes/sets are NOT actual disk savings or
// end-to-end throughput. Production acceptance requires the durable workload.
func BenchmarkNativeCapturedTerminalAccounting(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("isolated captured layout and policy required")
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
	b.Logf("policy_destination_digest=%s", policy.DestinationDigest())
	type cohort struct {
		store *SpineStore
		view  *spineView
		uris  []string
	}
	var cohorts []cohort
	for node, shard := range layout.Shards {
		budget := int64(layout.ShardCacheMiB(node)) << 20
		db, e := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: budget * 3 / 4, MemTableSize: uint64(budget / 4), MemTableStopWritesThreshold: 2})
		if e != nil {
			b.Fatal(e)
		}
		store := &SpineStore{db: db, policy: policy, buckets: map[int]bool{}}
		for _, bucket := range layout.Buckets(node) {
			store.buckets[bucket] = true
		}
		owner, c, e := db.Get([]byte("owner"))
		if e != nil {
			db.Close()
			b.Fatal(e)
		}
		same := string(owner) == shard.Token
		c.Close()
		if !same {
			db.Close()
			b.Fatal("capture ownership mismatch")
		}
		totals, c, e := db.Get(nativeURLTotalsKey)
		if e != nil {
			db.Close()
			b.Fatal(e)
		}
		original := bytes.Clone(totals)
		c.Close()
		view := &spineView{Pages: radix.New(), Origins: radix.New(), Next: 1 << 55, routingAccounting: true, reader: newSpineReadView(db.NewSnapshot(), &store.readDetails)}
		fixture := cohort{store: store, view: view}
		it, e := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
		if e != nil {
			b.Fatal(e)
		}
		examined := 0
		for it.First(); it.Valid() && len(fixture.uris) < 2048 && examined < 100000; it.Next() {
			examined++
			var row nativeURLReceipt
			if e = json.Unmarshal(it.Value(), &row); e != nil {
				b.Fatal(e)
			}
			if row.URI == "" || row.Responded || row.TerminalSeen {
				continue
			}
			if !store.buckets[readyBucket(site.Key(row.URI), 4096)] || !bytes.Equal(it.Key(), nativeURLKey(row.URI)) {
				b.Fatal("invalid captured receipt identity")
			}
			if e = policy.Check(row.URI); errors.Is(e, protection.ErrBlocked) {
				continue
			} else if e != nil {
				b.Fatal(e)
			}
			fixture.uris = append(fixture.uris, row.URI)
		}
		e = it.Error()
		it.Close()
		if e != nil {
			b.Fatal(e)
		}
		if len(fixture.uris) < 128 {
			b.Fatal("insufficient allowed unvisited captured receipts")
		}
		cohorts = append(cohorts, fixture)
		b.Cleanup(func() {
			raw, c, e := db.Get(nativeURLTotalsKey)
			if e != nil {
				b.Error(e)
			} else {
				if !bytes.Equal(raw, original) {
					b.Error("read-only accounting source changed")
				}
				c.Close()
			}
			view.reader.release()
			db.Close()
		})
		b.Logf("shard=%d examined=%d eligible_cohort=%d", node, examined, len(fixture.uris))
	}
	// An optional separate destination measures actual synchronous owner commits.
	// Captured shards above remain read-only; only selected allowed metadata is
	// seeded into fresh experimental databases. No queue or network starts.
	durable := os.Getenv("DELVER_NATIVE_ACCOUNTING_DURABLE_PATH")
	if durable != "" {
		durable = filepath.Join(durable, fmt.Sprintf("iterations-%d", b.N))
		if b.N > 2048*len(cohorts) {
			b.Fatal("durable benchmark exceeds distinct captured cohort")
		}
		if _, e := os.Stat(durable); !os.IsNotExist(e) {
			b.Fatal("durable benchmark requires a new isolated destination")
		}
		for n := range cohorts {
			old := &cohorts[n]
			store, e := OpenSpineStore(filepath.Join(durable, fmt.Sprint(n)), "accounting-durable-screen", layout.Buckets(n), layout.ShardCacheMiB(n), policy)
			if e != nil {
				b.Fatal(e)
			}
			b.Cleanup(func() {
				if e := store.Close(); e != nil {
					b.Error(e)
				}
			})
			for at := 0; at < len(old.uris); at += 128 {
				var edges []report.URL
				for _, uri := range old.uris[at:min(at+128, len(old.uris))] {
					edges = append(edges, report.URL{URI: uri})
				}
				if _, e = store.CommitEffects(context.Background(), NativeEffects{AccountURLs: true, Identity: fmt.Sprintf("known-%d", at), Edges: edges}); e != nil {
					b.Fatal(e)
				}
			}
			old.store = store
		}
	}
	var batchBytes, sets, urlSets int64
	beforeCPU := capturedHistoryCPU(b)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		fixture := &cohorts[n%len(cohorts)]
		uri := fixture.uris[(n/len(cohorts))%len(fixture.uris)]
		input := NativeEffects{Identity: fmt.Sprintf("terminal-accounting-%d", n), AccountURLs: true, Visited: []string{uri}, Record: &report.SavedRecord{Key: fmt.Sprintf("record-%d", n), URI: uri, Status: 200, Outcome: "success"}}
		if durable != "" {
			if _, e := fixture.store.CommitEffects(context.Background(), input); e != nil {
				b.Fatal(e)
			}
			continue
		}
		request, refs, _, e := fixture.store.prepareNativeEffects(input)
		if e != nil {
			b.Fatal(e)
		}
		view := *fixture.view
		view.accountingWrites = nil
		batch := fixture.store.db.NewBatch()
		e = policy.GuardMany(refs, func() error { return request.apply(&view, batch) })
		if e != nil {
			batch.Close()
			b.Fatal(e)
		}
		batchBytes += int64(len(batch.Repr()))
		reader := batch.Reader()
		for {
			_, key, _, ok, e := reader.Next()
			if e != nil {
				b.Fatal(e)
			}
			if !ok {
				break
			}
			sets++
			if len(key) == 33 && key[0] == 'U' {
				urlSets++
			}
		}
		batch.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(capturedHistoryCPU(b)-beforeCPU)/float64(b.N), "cpu-ns/op")
	if durable != "" {
		return
	}
	b.ReportMetric(float64(batchBytes)/float64(b.N), "prepared-bytes/op")
	b.ReportMetric(float64(sets)/float64(b.N), "prepared-records/op")
	b.ReportMetric(float64(urlSets)/float64(b.N), "url-sets/op")
}
