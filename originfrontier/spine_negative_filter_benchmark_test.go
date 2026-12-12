package originfrontier

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/iakinsey/delver/protection"
)

// Read-only screen against the full closed capture. A negative filter may only
// bypass a read, never discard work. Positive/false-positive matches retain the
// authoritative exact lookup. This benchmark does not enable a runtime cache.
func BenchmarkNativeCapturedNegativeFilter(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("closed isolated capture layout/current policy required")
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
		db      *pebble.DB
		filter  []byte
		keys    [][]byte
		present []bool
	}
	var cohorts []cohort
	fp := bloom.FilterPolicy(10)
	build := time.Now()
	total := 0
	for _, shard := range layout.Shards {
		db, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: int64(layout.CacheMiB/len(layout.Shards)) << 18})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			if err := db.Close(); err != nil {
				b.Error(err)
			}
		})
		snapshot := db.NewSnapshot()
		defer snapshot.Close()
		scan, err := snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
		if err != nil {
			b.Fatal(err)
		}
		writer := fp.NewWriter(pebble.TableFilter)
		c := cohort{db: db}
		n := 0
		for scan.First(); scan.Valid(); scan.Next() {
			if len(scan.Key()) != 33 {
				b.Fatal("invalid native URL hash")
			}
			writer.AddKey(scan.Key())
			n++
			if len(c.keys) < 4096 {
				c.keys = append(c.keys, append([]byte(nil), scan.Key()...))
				c.present = append(c.present, true)
			}
		}
		if err = scan.Error(); err != nil {
			b.Fatal(err)
		}
		scan.Close()
		c.filter = writer.Finish(nil)
		total += n
		if len(c.keys) < 1024 {
			b.Fatal("insufficient real captured identities")
		}
		// Deterministic missing-key mutations of the current captured key cohort.
		// Existence is verified first; these are never used as network destinations.
		for i := 0; i < 4096; i++ {
			hash := sha256.Sum256(append(append([]byte("negative-read-screen/"), c.keys[i]...), byte(i), byte(i>>8)))
			key := append([]byte{'U'}, hash[:]...)
			_, closer, e := db.Get(key)
			if e == nil {
				closer.Close()
				b.Fatal("missing-key mutation unexpectedly exists")
			}
			if e != pebble.ErrNotFound {
				b.Fatal(e)
			}
			c.keys = append(c.keys, key)
			c.present = append(c.present, false)
		}
		cohorts = append(cohorts, c)
		b.Logf("captured_keys=%d filter_bytes=%d", n, len(c.filter))
	}
	b.Logf("filter_build_seconds=%.6f captured_keys=%d", time.Since(build).Seconds(), total)
	ctx := context.Background()
	for pair := 0; pair < 5; pair++ {
		for _, mode := range []struct {
			name   string
			filter bool
		}{{"baseline", false}, {"candidate", true}, {"unchanged-control", false}} {
			b.Run(fmt.Sprintf("pair-%d/%s", pair+1, mode.name), func(b *testing.B) {
				var skipped int64
				before := capturedHistoryCPU(b)
				b.ReportAllocs()
				b.ResetTimer()
				for turn := 0; turn < b.N; turn++ {
					c := cohorts[turn%len(cohorts)]
					for j := 0; j < 128; j++ {
						if err := ctx.Err(); err != nil {
							b.Fatal(err)
						}
						// Alternate present and absent records, rotating through actual state.
						at := ((turn/len(cohorts)*64 + j/2) % 4096) + (j%2)*4096
						key := c.keys[at]
						want := c.present[at]
						if mode.filter && !fp.MayContain(pebble.TableFilter, c.filter, key) {
							if want {
								b.Fatal("false negative")
							}
							skipped++
							continue
						}
						_, closer, e := c.db.Get(key)
						if e == nil {
							closer.Close()
						}
						if want && e != nil || !want && e != pebble.ErrNotFound {
							b.Fatal("exact lookup changed", want, e)
						}
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(capturedHistoryCPU(b)-before)/float64(b.N), "cpu-ns/op")
				b.ReportMetric(float64(skipped)/float64(b.N), "avoided-reads/op")
			})
		}
	}
}

func TestCapturedNegativeFilterReaderContract(t *testing.T) {
	fp := bloom.FilterPolicy(10)
	writer := fp.NewWriter(pebble.TableFilter)
	var keys [][]byte
	for i := 0; i < 512; i++ {
		key := nativeURLKey(fmt.Sprint("https://fixture.test/", i))
		writer.AddKey(key)
		keys = append(keys, key)
	}
	encoded := writer.Finish(nil)
	for _, key := range keys {
		if !fp.MayContain(pebble.TableFilter, encoded, key) {
			t.Fatal("false negative for inserted key")
		}
	}
	missed := 0
	for i := 512; i < 1024; i++ {
		if !fp.MayContain(pebble.TableFilter, encoded, nativeURLKey(fmt.Sprint("https://fixture.test/", i))) {
			missed++
		}
	}
	if missed < 450 {
		t.Fatal("unexpectedly ineffective negative filter", missed)
	}
}
