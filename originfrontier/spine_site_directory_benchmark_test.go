package originfrontier

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// Screening only: a bounded metadata cohort from a closed protected capture.
// This does not mutate the source, delete records, or implement a runtime index.
// Compare the identical receipt set and verify the same matching IDs each pass.
func BenchmarkCapturedReceiptSiteDirectory(b *testing.B) {
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	if layoutPath == "" || policyPath == "" {
		b.Fatal("closed capture layout and current protection policy required")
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
	active := policy.RecoveryPolicy()
	selector, err := newNativeAccountingSelector(active.Entries, active.Targets)
	if err != nil {
		b.Fatal(err)
	}
	db, err := pebble.Open(filepath.Join(b.TempDir(), "directory-screen"), &pebble.Options{CacheSize: 16 << 20})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	type link struct {
		key  []byte
		site string
		id   uint64
	}
	var links []link
	counts := map[string]int{}
	for _, shard := range layout.Shards {
		source, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: 4 << 20})
		if err != nil {
			b.Fatal(err)
		}
		it, err := source.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
		if err != nil {
			b.Fatal(err)
		}
		batch := db.NewBatch()
		for it.First(); it.Valid() && len(links) < 100000; it.Next() {
			var r nativeURLReceipt
			if err := json.Unmarshal(it.Value(), &r); err != nil {
				b.Fatal(err)
			}
			location := r.URI
			if location == "" {
				location = site.HTTPURL(r.Host)
			}
			if selector.matches(r.Host, it.Key()) || policy.Check(location) != nil {
				continue
			}
			if len(it.Key()) != 33 || r.ID == 0 {
				b.Fatal("invalid captured receipt")
			}
			// Source IDs are shard-local. Allocate a screen-only ID without altering
			// the receipt payload or source ownership; source hashes stay exact.
			id := uint64(len(links) + 1)
			key := bytes.Clone(it.Key())
			name := site.Key(r.Host)
			if err := batch.Set(key, it.Value(), nil); err != nil {
				b.Fatal(err)
			}
			if err := batch.Set(nativeURLIndex(id), key, nil); err != nil {
				b.Fatal(err)
			}
			links = append(links, link{key, name, id})
			counts[name]++
			if len(links)%128 == 0 {
				if err := batch.Commit(pebble.Sync); err != nil {
					b.Fatal(err)
				}
				batch.Close()
				batch = db.NewBatch()
			}
		}
		if err := it.Error(); err != nil {
			b.Fatal(err)
		}
		it.Close()
		source.Close()
		if err := batch.Commit(pebble.Sync); err != nil {
			b.Fatal(err)
		}
		batch.Close()
		if len(links) >= 100000 {
			break
		}
	}
	if len(links) < 1000 {
		b.Fatal("capture cohort too small")
	}
	if err := db.Flush(); err != nil {
		b.Fatal(err)
	}
	before := db.Metrics().DiskSpaceUsage()
	prefix := func(name string) []byte { h := sha256.Sum256([]byte(name)); return append([]byte{'J'}, h[:16]...) }
	batch := db.NewBatch()
	started := time.Now()
	for i, l := range links {
		key := append(prefix(l.site), make([]byte, 8)...)
		binary.BigEndian.PutUint64(key[17:], l.id)
		if err := batch.Set(key, nil, nil); err != nil {
			b.Fatal(err)
		}
		if (i+1)%128 == 0 {
			if err := batch.Commit(pebble.Sync); err != nil {
				b.Fatal(err)
			}
			batch.Close()
			batch = db.NewBatch()
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		b.Fatal(err)
	}
	batch.Close()
	if err := db.Flush(); err != nil {
		b.Fatal(err)
	}
	b.Logf("cohort=%d sites=%d directory_build_ms=%.3f disk_before=%d disk_after=%d", len(links), len(counts), float64(time.Since(started).Microseconds())/1000, before, db.Metrics().DiskSpaceUsage())
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] == counts[names[j]] {
			return names[i] < names[j]
		}
		return counts[names[i]] > counts[names[j]]
	})
	selected := map[string]bool{}
	for _, name := range names[:min(2, len(names))] {
		selected[name] = true
	}
	var wantCount int
	var wantXOR uint64
	for _, l := range links {
		if selected[l.site] {
			wantCount++
			wantXOR ^= l.id
		}
	}
	ids := map[string]uint64{}
	for _, l := range links {
		ids[string(l.key)] = l.id
	}
	for pair := 0; pair < 5; pair++ {
		for _, mode := range []string{"scan", "directory", "unchanged-control"} {
			b.Run(fmt.Sprintf("pair%d/%s", pair, mode), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for n := 0; n < b.N; n++ {
					count, examined := 0, 0
					var xor uint64
					if mode != "directory" {
						it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
						if err != nil {
							b.Fatal(err)
						}
						for it.First(); it.Valid(); it.Next() {
							examined++
							var r nativeURLReceipt
							if err := json.Unmarshal(it.Value(), &r); err != nil {
								b.Fatal(err)
							}
							if selected[site.Key(r.Host)] {
								count++
								xor ^= ids[string(it.Key())]
							}
						}
						if err := it.Error(); err != nil {
							b.Fatal(err)
						}
						it.Close()
					} else {
						for name := range selected {
							lo := prefix(name)
							hi := append([]byte(nil), lo...)
							for i := len(hi) - 1; i >= 0; i-- {
								hi[i]++
								if hi[i] != 0 {
									break
								}
							}
							it, err := db.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
							if err != nil {
								b.Fatal(err)
							}
							for it.First(); it.Valid(); it.Next() {
								examined++
								if len(it.Key()) != 25 {
									b.Fatal("invalid directory key")
								}
								id := binary.BigEndian.Uint64(it.Key()[17:])
								key, c, err := db.Get(nativeURLIndex(id))
								if err != nil {
									b.Fatal(err)
								}
								raw, closeRaw, err := db.Get(key)
								c.Close()
								if err != nil {
									b.Fatal(err)
								}
								var r nativeURLReceipt
								err = json.Unmarshal(raw, &r)
								closeRaw.Close()
								if err != nil {
									b.Fatal(err)
								}
								if selected[site.Key(r.Host)] {
									count++
									xor ^= id
								}
							}
							if err := it.Error(); err != nil {
								b.Fatal(err)
							}
							it.Close()
						}
					}
					if count != wantCount || xor != wantXOR {
						b.Fatal("directory changed matching identities", count, wantCount, xor, wantXOR)
					}
					b.ReportMetric(float64(examined), "receipts/op")
				}
			})
		}
	}
}
