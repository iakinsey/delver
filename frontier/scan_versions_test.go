package frontier

import (
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

// Preserve the deployed seek-only path for reproducible comparisons.
func seekOnlyVersionSkip(it *badger.Iterator, key string) {
	it.Next()
	if it.Valid() && string(it.Item().Key()) == key {
		it.Seek([]byte(key + "\x00"))
	}
}

func versionedScanFixture(t testing.TB, versions, count int) *badger.DB {
	t.Helper()
	opts := badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithSyncWrites(true).
		WithNumVersionsToKeep(versions + 1).WithNumCompactors(0).WithBlockCacheSize(16 << 20)
	db, err := badger.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([][]byte, count)
	for n := range keys {
		keys[n] = []byte(fmt.Sprintf("idx/%08d", n))
	}
	for version := 0; version < versions; version++ {
		err = db.Update(func(tx *badger.Txn) error {
			for n, key := range keys {
				if version == versions-1 && n%4 != 0 {
					if err := tx.Delete(key); err != nil {
						return err
					}
				} else if err := tx.Set(key, []byte("value")); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = badger.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func physicalVersionPass(db *badger.DB, skip func(*badger.Iterator, string)) (int, int, error) {
	visited, live := 0, 0
	err := db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.AllVersions = true
		opts.PrefetchValues = false
		opts.Prefix = []byte("idx/")
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); {
			key := string(it.Item().Key())
			visited++
			if !it.Item().IsDeletedOrExpired() {
				live++
			}
			skip(it, key)
		}
		return nil
	})
	return visited, live, err
}

func TestBoundedSequentialVersionSkipPreservesLatestKeys(t *testing.T) {
	for _, versions := range []int{1, 2, 4, 16, 64} {
		t.Run(fmt.Sprint(versions), func(t *testing.T) {
			db := versionedScanFixture(t, versions, 32)
			for _, skip := range []func(*badger.Iterator, string){seekOnlyVersionSkip, nextPhysicalKey} {
				n, live, err := physicalVersionPass(db, skip)
				require.NoError(t, err)
				require.Equal(t, 32, n)
				require.Equal(t, 8, live, "old values must never resurrect tombstoned keys")
			}
		})
	}
}

func BenchmarkPhysicalVersionCursor(b *testing.B) {
	for _, versions := range []int{1, 2, 4, 16} {
		b.Run(fmt.Sprintf("versions_%d", versions), func(b *testing.B) {
			db := versionedScanFixture(b, versions, 2048)
			for _, candidate := range []struct {
				name string
				skip func(*badger.Iterator, string)
			}{{"seek", seekOnlyVersionSkip}, {"sequential", nextPhysicalKey}} {
				b.Run(candidate.name, func(b *testing.B) {
					b.ReportAllocs()
					for n := 0; n < b.N; n++ {
						visited, live, err := physicalVersionPass(db, candidate.skip)
						if err != nil || visited != 2048 || live != 512 {
							b.Fatalf("visited=%d live=%d error=%v", visited, live, err)
						}
					}
				})
			}
		})
	}
}
