package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

// Isolate iterator setup against many on-disk tables whose key ranges do not
// overlap the cleanup namespaces. Real frontiers accumulate thousands of
// tables; a tiny, entirely in-memory fixture cannot measure prefix filtering.
func BenchmarkProcessingSSTCleanup(b *testing.B) {
	s := processingFixture(b, false, 128)
	options := badger.DefaultOptions(s.params.Path).WithLogger(nil).WithSyncWrites(true).
		WithMemTableSize(1 << 20).WithBaseTableSize(1 << 20).WithValueThreshold(1024).
		WithNumCompactors(0).WithNumLevelZeroTables(1000).WithNumLevelZeroTablesStall(1001)
	if err := s.db.Close(); err != nil {
		b.Fatal(err)
	}
	var err error
	s.db, err = badger.Open(options)
	if err != nil {
		b.Fatal(err)
	}
	for start := 0; start < 32768; start += 128 {
		if err = s.db.Update(func(tx *badger.Txn) error {
			for i := start; i < start+128; i++ {
				if err := tx.Set([]byte(fmt.Sprintf("z/synthetic/%08d", i)), []byte(strings.Repeat(fmt.Sprintf("%08x", i), 64))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	if err = s.db.Close(); err != nil {
		b.Fatal(err)
	}
	s.db, err = badger.Open(options)
	if err != nil {
		b.Fatal(err)
	}
	if len(s.db.Tables()) < 8 {
		b.Fatal("fixture did not create enough SSTables")
	}
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	b.ReportAllocs()
	b.ResetTimer()
	cpu := frontierBenchmarkCPU()
	for i := 0; i < b.N; i++ {
		if err := s.PurgeMatching(context.Background(), match); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(frontierBenchmarkCPU()-cpu)/float64(b.N), "cpu-ns/op")
	b.ReportMetric(float64(len(s.db.Tables())), "sstables")
	b.StopTimer()
	if err := s.VerifyNoMatches(context.Background(), match); err != nil {
		b.Fatal(err)
	}
}

func processingFamilyFixture(tb testing.TB, s *Store, count int) {
	tb.Helper()
	for family := 0; family < count; family++ {
		f := TrapFamily{ID: fmt.Sprintf("synthetic-%d", family), Signature: make([]uint64, 64)}
		r := repeatedFamily{Family: repetition.Family{ID: f.ID}, Prototype: repetition.Profile{Structure: make([]uint64, 64)}}
		for page := 0; page < 100; page++ {
			host := fmt.Sprintf("member-%d.test", page%8)
			uri := fmt.Sprintf("http://%s/%d/%d", host, family, page)
			f.Observations = append(f.Observations, TrapMeasurement{Site: host, URI: uri, Novelty: .1, Links: 20})
			r.Evidence = append(r.Evidence, repeatedEvidence{Site: host, repeatedObservation: repeatedObservation{URI: uri, Event: fmt.Sprintf("event-%d-%d", family, page), Family: f.ID, Eligible: true}})
		}
		if err := s.db.Update(func(tx *badger.Txn) error {
			if err := write(tx, "trap/family/"+f.ID, f); err != nil {
				return err
			}
			return write(tx, "repeated/family/"+f.ID, r)
		}); err != nil {
			tb.Fatal(err)
		}
	}
}

func BenchmarkProcessingFamilyVerification(b *testing.B) {
	s := processingFixture(b, false, 128)
	processingFamilyFixture(b, s, 100)
	baseMatch := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	var lookups, scanned int64
	match := func(raw string) bool { lookups++; return baseMatch(raw) }
	ctx := protection.WithCleanupReporter(context.Background(), func(n int64) { scanned += n })
	b.ReportAllocs()
	b.ResetTimer()
	cpu := frontierBenchmarkCPU()
	for i := 0; i < b.N; i++ {
		if err := s.VerifyNoMatches(ctx, match); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(frontierBenchmarkCPU()-cpu)/float64(b.N), "cpu-ns/op")
	b.ReportMetric(float64(lookups)/float64(b.N), "match-lookups/op")
	b.ReportMetric(float64(scanned)/float64(b.N), "records-scanned/op")
}

// These benchmarks use only existing storage interfaces so the same fixtures
// can be compiled against the unchanged baseline. Setup is outside the timer.
func processingFixture(tb testing.TB, mixed bool, count int) *Store {
	tb.Helper()
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: filepath.Join(tb.TempDir(), "db"), RepeatedPages: &settings, MaxPending: count + 1})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { s.Close() })
	for start := 0; start < count; start += 128 {
		requests := make([]message.FetcherRequest, min(128, count-start))
		for i := range requests {
			requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://site-%d.test/page/%d", (start+i)%32, start+i), Origin: "http://source.test/directory", ScopeRoot: "http://source.test/", Depth: 3, Hops: 2}
		}
		id := fmt.Sprintf("processing-%d", start)
		if err = s.StageDiscovery(context.Background(), id, requests); err != nil {
			tb.Fatal(err)
		}
	}
	if mixed {
		err = s.db.Update(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.Prefix = []byte("discovery/")
			it := tx.NewIterator(opts)
			defer it.Close()
			for it.Rewind(); it.Valid(); it.Next() {
				marker := string(it.Item().Key())
				var c repeatedChunk
				for i := 0; i < 128; i++ {
					if i%2 == 0 {
						bitSet(&c.Normal, i)
					} else {
						bitSet(&c.Repeated, i)
					}
				}
				if err := s.writeChunkRouting(tx, marker, c); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			tb.Fatal(err)
		}
	}
	return s
}

func BenchmarkProcessingSelection(b *testing.B) {
	for _, mixed := range []bool{false, true} {
		b.Run(fmt.Sprintf("mixed-%t", mixed), func(b *testing.B) {
			s := processingFixture(b, mixed, 16384)
			b.ReportAllocs()
			b.ResetTimer()
			cpu := frontierBenchmarkCPU()
			for i := 0; i < b.N; i++ {
				if err := s.db.View(func(tx *badger.Txn) error {
					entries, ready, err := s.repeatedDiscoveryWindow(tx, 4096)
					if err != nil || !ready || len(entries) != 4096 {
						return fmt.Errorf("selection: %d %t %v", len(entries), ready, err)
					}
					return nil
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(frontierBenchmarkCPU()-cpu)/float64(b.N), "cpu-ns/op")
		})
	}
}

func BenchmarkProcessingCleanup(b *testing.B) {
	for _, every := range []int{0, 128, 2} {
		b.Run(fmt.Sprintf("match-every-%d", every), func(b *testing.B) {
			b.ReportAllocs()
			var cpu, commits, scanned, written, writes int64
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				s := processingFixture(b, false, 8192)
				if every != 0 {
					if err := s.db.Update(func(tx *badger.Txn) error {
						opts := badger.DefaultIteratorOptions
						opts.Prefix = []byte("staged/")
						it := tx.NewIterator(opts)
						defer it.Close()
						n := 0
						for it.Rewind(); it.Valid(); it.Next() {
							n++
							if n%every != 0 {
								continue
							}
							key := string(it.Item().Key())
							var r message.FetcherRequest
							if err := read(tx, key, &r); err != nil {
								return err
							}
							r.URI = fmt.Sprintf("http://blocked.test/%d", n)
							if err := write(tx, key, r); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						b.Fatal(err)
					}
				}
				match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
				ctx := protection.WithCleanupReporter(context.Background(), func(n int64) { scanned += n })
				beforeVersion := admissionVersion(s)
				beforeWrites, beforeWritten := repeatedProcessWrites()
				before := frontierBenchmarkCPU()
				b.StartTimer()
				if err := s.PurgeMatching(ctx, match); err != nil {
					b.Fatal(err)
				}
				if err := s.VerifyNoMatches(ctx, match); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				cpu += frontierBenchmarkCPU() - before
				commits += int64(admissionVersion(s) - beforeVersion)
				afterWrites, afterWritten := repeatedProcessWrites()
				written += afterWritten - beforeWritten
				writes += afterWrites - beforeWrites
				counts, err := s.Counts()
				want := int64(8192)
				if every > 0 {
					want -= int64(8192 / every)
				}
				if err != nil || counts["deferred_discoveries"] != want {
					b.Fatal(counts, want, err)
				}
				if err = s.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/op")
			b.ReportMetric(float64(commits)/float64(b.N), "commits/op")
			b.ReportMetric(float64(scanned)/float64(b.N), "records-scanned/op")
			b.ReportMetric(float64(written)/float64(b.N), "kernel-written-bytes/op")
			b.ReportMetric(float64(writes)/float64(b.N), "write-syscalls/op")
		})
	}
}
