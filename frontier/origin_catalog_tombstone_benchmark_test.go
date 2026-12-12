package frontier

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// Isolate the ready-directory iterator's physical-history cost. These are
// synthetic index entries, not a complete frontier or a throughput benchmark.
func BenchmarkOriginDirectoryRetainedTombstones(b *testing.B) {
	benchmarkOriginRetainedTombstones(b, false)
}

func BenchmarkOriginOrderRetainedTombstones(b *testing.B) {
	benchmarkOriginRetainedTombstones(b, true)
}

func benchmarkOriginRetainedTombstones(b *testing.B, ordered bool) {
	for _, history := range []int{0, 10000, 100000, 1000000} {
		b.Run(fmt.Sprint(history), func(b *testing.B) {
			db, err := badger.Open(frontierOptions(filepath.Join(b.TempDir(), "db"), 64))
			require.NoError(b, err)
			defer db.Close()
			key := func(n int) []byte {
				return catalogReadyKey(catalogOrigin{ID: uint64(n + 1)}, 0, 'b', Candidate{Sequence: int64(n + 1), Request: message.FetcherRequest{Depth: 1}})
			}
			batch := db.NewWriteBatch()
			for n := 0; n <= history; n++ {
				require.NoError(b, batch.Set(key(n), catalogNumber(uint64(n+1))))
			}
			require.NoError(b, batch.Flush())
			batch.Cancel()
			pinned := db.NewTransaction(false)
			defer pinned.Discard()
			batch = db.NewWriteBatch()
			for n := 0; n < history; n++ {
				require.NoError(b, batch.Delete(key(n)))
			}
			require.NoError(b, batch.Flush())
			batch.Cancel()
			if ordered {
				require.NoError(b, db.Update(func(tx *badger.Txn) error {
					return orderSet(tx, catalogReadyPrefix(0, 'b'), key(history), uint64(history+1))
				}))
			}
			// Finish setup compaction before attributing allocations and CPU to
			// queries. The pinned reader still retains the obsolete versions.
			require.NoError(b, db.Flatten(1))
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				err := db.View(func(tx *badger.Txn) error {
					if ordered {
						root, err := orderRoot(tx, catalogReadyPrefix(0, 'b'))
						if err != nil {
							return err
						}
						_, value, err := orderLowerBound(tx, root, catalogReadyPrefix(0, 'b'))
						if err != nil {
							return err
						}
						if value != uint64(history+1) {
							return fmt.Errorf("ordered ready head lost")
						}
						return nil
					}
					directory := newCatalogDirectory(tx, catalogReadyPrefix(0, 'b'), nil, true)
					defer directory.close()
					choice, found, err := directory.peek()
					if err != nil {
						return err
					}
					if !found || choice.id != uint64(history+1) {
						return fmt.Errorf("ready head lost after retained tombstones")
					}
					return nil
				})
				require.NoError(b, err)
			}
		})
	}
}
