package frontier

// Differential ordering and transactional recovery tests for the compact index.

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestOriginOrderPrototypeAbortPreservesRoot(t *testing.T) {
	db := newCatalogFixture(t, false).db
	prefix, key := []byte("pending/"), []byte("pending/one")
	require.NoError(t, db.Update(func(tx *badger.Txn) error { return orderSet(tx, prefix, key, 11) }))
	err := db.Update(func(tx *badger.Txn) error {
		if err := orderRemove(tx, prefix, key); err != nil {
			return err
		}
		if err := orderSet(tx, prefix, []byte("pending/two"), 22); err != nil {
			return err
		}
		return fmt.Errorf("abort")
	})
	require.Error(t, err)
	require.NoError(t, db.View(func(tx *badger.Txn) error {
		root, err := orderRoot(tx, prefix)
		require.NoError(t, err)
		got, value, err := orderLowerBound(tx, root, prefix)
		require.NoError(t, err)
		require.Equal(t, key, got)
		require.EqualValues(t, 11, value)
		return nil
	}))
}

func BenchmarkOriginOrderPrototypeMutation(b *testing.B) {
	for _, active := range []int{1, 128, 4096} {
		b.Run(fmt.Sprint(active), func(b *testing.B) {
			db, err := badger.Open(frontierOptions(filepath.Join(b.TempDir(), "db"), 64))
			require.NoError(b, err)
			defer db.Close()
			prefix := []byte("ready/")
			key := func(n int) []byte { return append(append([]byte{}, prefix...), catalogNumber(uint64(n+1))...) }
			for start := 0; start < active; start += 128 {
				require.NoError(b, db.Update(func(tx *badger.Txn) error {
					for n := start; n < min(start+128, active); n++ {
						if err := orderSet(tx, prefix, key(n), uint64(n+1)); err != nil {
							return err
						}
					}
					return nil
				}))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				require.NoError(b, db.Update(func(tx *badger.Txn) error {
					if err := orderRemove(tx, prefix, key(n)); err != nil {
						return err
					}
					return orderSet(tx, prefix, key(n+active), uint64(n+active+1))
				}))
			}
		})
	}
}

func TestOriginOrderPrototypeMatchesSortedKeys(t *testing.T) {
	db := newCatalogFixture(t, false).db
	rng := rand.New(rand.NewSource(171852))
	keys := [][]byte{nil, {}, {0}, {0, 0}, {0, 1}, {255}, {255, 0}}
	for n := 0; n < 300; n++ {
		key := make([]byte, rng.Intn(50)+1)
		_, _ = rng.Read(key)
		keys = append(keys, key)
	}
	want := map[string]uint64{}
	readiness := map[string]int64{}
	var root uint64
	for step := 0; step < 1200; step++ {
		key := keys[rng.Intn(len(keys))]
		insert := rng.Intn(3) != 0
		deadline := int64(rng.Intn(3) * 100)
		require.NoError(t, db.Update(func(tx *badger.Txn) (err error) {
			if insert {
				root, err = orderInsert(tx, root, key, uint64(step+1), deadline)
			} else {
				root, err = orderDelete(tx, root, key)
			}
			return err
		}))
		if insert {
			want[string(key)] = uint64(step + 1)
			readiness[string(key)] = deadline
		} else {
			delete(want, string(key))
			delete(readiness, string(key))
		}
		sorted := make([]string, 0, len(want))
		for k := range want {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		require.NoError(t, db.View(func(tx *badger.Txn) error {
			for _, target := range append(keys[:8:8], key) {
				got, value, err := orderLowerBound(tx, root, target)
				require.NoError(t, err)
				at := sort.SearchStrings(sorted, string(target))
				if at == len(sorted) {
					require.Zero(t, value)
				} else {
					require.Equal(t, sorted[at], string(got))
					require.Equal(t, want[sorted[at]], value)
				}
				for _, clock := range []int64{0, 100, 250, 50} {
					got, value, err := orderReadyLowerBound(tx, root, target, clock, nil)
					require.NoError(t, err)
					at := sort.SearchStrings(sorted, string(target))
					for at < len(sorted) && readiness[sorted[at]] > clock {
						at++
					}
					if at == len(sorted) {
						require.Zero(t, value)
					} else {
						require.Equal(t, sorted[at], string(got))
						require.Equal(t, want[sorted[at]], value)
					}
				}
			}
			return nil
		}))
	}
	// Validate a serialized root checkpoint, not a process-only root pointer.
	require.NoError(t, db.Update(func(tx *badger.Txn) error { return catalogWrite(tx, []byte("mc/order/root"), root) }))
	require.NoError(t, db.View(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte("mc/order/root"))
		if err != nil {
			return err
		}
		return item.Value(func(raw []byte) error {
			var restored uint64
			if err := json.Unmarshal(raw, &restored); err != nil {
				return err
			}
			require.Equal(t, root, restored)
			return nil
		})
	}))
}
