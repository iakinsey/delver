package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Run only against a closed, isolated capture under its owning measurement
// lock. It opens engine snapshots read-only and makes no destination requests.
// One setup supplies five alternating reader-count pairs plus unchanged
// controls, avoiding network variability and repeated fixture reconstruction.
func BenchmarkNativeCapturedHistoryReaders(b *testing.B) {
	coldComparison := os.Getenv("DELVER_NATIVE_COLD_HISTORY") == "1"
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("DELVER_NATIVE_HISTORY_LAYOUT and DELVER_NATIVE_HISTORY_POLICY must identify an isolated closed metadata capture")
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
	ctx := context.Background()
	type cohort struct {
		db      *pebble.DB
		view    *spineView
		plain   *spineView
		puts    []readyCommand
		visited []bool
	}
	var cohorts []cohort
	digest := sha256.New()
	total := 0
	// Match the deployed native block-cache allocation, shared across shards.
	for node, shard := range layout.Shards {
		var db *pebble.DB
		var view *spineView
		var closeDB func() error
		if coldComparison {
			resolved, e := filepath.EvalSymlinks(shard.Path)
			if e != nil || resolved != shard.Path || !isolatedCapturedShardPath(resolved) {
				b.Fatal("cold comparison requires closed isolated shards", e)
			}
			store, e := OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
			if e != nil {
				b.Fatal(e)
			}
			if store.cold == nil {
				store.Close()
				b.Fatal("prepare a valid captured cold snapshot first", node)
			}
			db, closeDB = store.db, store.Close
			view, err = store.acquireSpineView(true)
		} else {
			db, err = pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.CacheMiB/len(layout.Shards)) << 18})
			if err == nil {
				view, closeDB = &spineView{reader: newSpineReadView(db.NewSnapshot())}, db.Close
			}
		}
		if err != nil {
			if closeDB != nil {
				closeDB()
			}
			b.Fatal(err)
		}
		before, closer, err := db.Get(nativeURLTotalsKey)
		if err != nil {
			b.Fatal(err)
		}
		before = append([]byte(nil), before...)
		closer.Close()
		b.Cleanup(func() {
			after, closer, err := db.Get(nativeURLTotalsKey)
			if err != nil {
				b.Error(err)
			} else {
				if string(after) != string(before) {
					b.Error("read-only benchmark changed native counts")
				}
				closer.Close()
			}
			view.reader.release()
			if err := closeDB(); err != nil {
				b.Error(err)
			}
		})
		c := cohort{db: db, view: view}
		plain := *view
		plain.cold = nil
		c.plain = &plain
		scan, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
		if err != nil {
			b.Fatal(err)
		}
		scanned := 0
		for scan.First(); scan.Valid() && len(c.puts) < 32768 && scanned < 2000000; scan.Next() {
			scanned++
			var row nativeURLReceipt
			if err = json.Unmarshal(scan.Value(), &row); err != nil {
				b.Fatal(err)
			}
			if row.URI == "" {
				continue
			}
			if err = policy.Check(row.URI); errors.Is(err, protection.ErrBlocked) {
				continue
			} else if err != nil {
				b.Fatal(err)
			}
			if layout.Owner(site.Key(row.URI)) != node {
				b.Fatal("foreign captured receipt")
			}
			key := nativeURLKey(row.URI)
			if string(key) != string(scan.Key()) {
				b.Fatal("captured receipt identity mismatch")
			}
			digest.Write(key)
			c.puts = append(c.puts, readyCommand{work: Work{URL: row.URI}})
			c.visited = append(c.visited, row.Responded)
			if coldComparison {
				u, e := url.Parse(row.URI)
				if e != nil {
					b.Fatal(e)
				}
				query := u.Query()
				query.Set("__delver_cold_history_probe", "1")
				u.RawQuery = query.Encode()
				missing, _, e := report.Normalize(u.String())
				if e != nil {
					b.Fatal(e)
				}
				if policy.Check(missing) == nil {
					_, closer, e := view.reader.snapshot.Get(nativeURLKey(missing))
					if e == nil {
						closer.Close()
					} else if !errors.Is(e, pebble.ErrNotFound) {
						b.Fatal(e)
					}
					if errors.Is(e, pebble.ErrNotFound) {
						c.puts = append(c.puts, readyCommand{work: Work{URL: missing}})
						c.visited = append(c.visited, false)
					}
				}
			}
		}
		if err = scan.Error(); err != nil {
			b.Fatal(err)
		}
		scan.Close()
		if len(c.puts) < 1024 {
			b.Fatal("insufficient protected captured identities for history comparison", node, len(c.puts))
		}
		if coldComparison {
			// Actual discoveries do not arrive sorted by their URL hashes.
			// Keep the exact same deterministic mix/order for every variant.
			rand.New(rand.NewSource(0xc01d+int64(node))).Shuffle(len(c.puts), func(i, j int) {
				c.puts[i], c.puts[j] = c.puts[j], c.puts[i]
				c.visited[i], c.visited[j] = c.visited[j], c.visited[i]
			})
		}
		total += len(c.puts)
		cohorts = append(cohorts, c)
	}

	b.Logf("protected captured workset: %d identities, %d shards, sha256=%x", total, len(cohorts), digest.Sum(nil))
	q := &PagedQueue{}
	for repetition := 0; repetition < 5; repetition++ {
		modes := []struct {
			name    string
			workers int
		}{{"baseline", 1}, {"candidate", 4}, {"unchanged-control", 1}}
		if coldComparison {
			for i := range modes {
				modes[i].workers = 4
			}
			if repetition%2 == 1 {
				modes[0], modes[1] = modes[1], modes[0]
			}
		}
		for _, mode := range modes {
			b.Run(fmt.Sprintf("pair-%d/%s", repetition+1, mode.name), func(b *testing.B) {
				var misses int64
				for _, c := range cohorts {
					misses += c.db.Metrics().BlockCache.Misses
				}
				cpuStart := capturedHistoryCPU(b)
				b.ReportAllocs()
				b.ResetTimer()
				for turn := 0; turn < b.N; turn++ {
					c := &cohorts[turn%len(cohorts)]
					start := ((turn / len(cohorts)) * 128) % (len(c.puts) - 127)
					view := c.view
					if coldComparison && mode.name != "candidate" {
						// The current owner-only-cache baseline already pays for
						// its filter. Hold that exact cache budget and pinned view
						// constant; only preflight access differs in this screen.
						view = c.plain
					}
					got := q.lookupNativeHistoryBatch(ctx, view, c.puts[start:start+128], mode.workers)
					for i, row := range got {
						if row.err != nil || row.keep == c.visited[start+i] || (row.visited != "") != c.visited[start+i] {
							b.Fatal("historical lookup result changed", i, row.err)
						}
					}
				}
				b.StopTimer()
				cpu := capturedHistoryCPU(b) - cpuStart
				b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/op")
				for _, c := range cohorts {
					misses -= c.db.Metrics().BlockCache.Misses
				}
				b.ReportMetric(float64(-misses)/float64(b.N), "cache-misses/op")
				b.ReportMetric(128, "lookups/op")
			})
		}
	}
}

func capturedHistoryCPU(b *testing.B) int64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		b.Fatal(err)
	}
	return (usage.Utime.Sec+usage.Stime.Sec)*1000000000 + (usage.Utime.Usec+usage.Stime.Usec)*1000
}
