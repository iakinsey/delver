package frontier

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func catalogState(t *testing.T, m *originCatalogModel) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("mc/")); it.ValidForPrefix([]byte("mc/")); it.Next() {
			key := string(it.Item().Key())
			if strings.HasPrefix(key, "mc/order/") {
				if strings.HasPrefix(key, "mc/order/root/") {
					prefix := []byte(strings.TrimPrefix(key, "mc/order/root/"))
					root, err := orderRoot(tx, prefix)
					require.NoError(t, err)
					start := prefix
					for {
						entry, id, err := orderLowerBound(tx, root, start)
						require.NoError(t, err)
						if id == 0 {
							break
						}
						item, err := tx.Get(entry)
						require.NoError(t, err)
						raw, err := item.ValueCopy(nil)
						require.NoError(t, err)
						require.Equal(t, catalogNumber(id), raw)
						out["logical-order/"+string(entry)] = fmt.Sprint(id)
						start = append(append([]byte{}, entry...), 0)
					}
				}
				continue
			}
			value, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			out[string(it.Item().Key())] = string(value)
		}
		return nil
	}))
	return out
}

// Compare every durable boundary with full head rebuilding, including class
// changes and updates to non-head records that must not displace a better head.
func TestOriginCatalogIncrementalHeadsMatchFullRebuild(t *testing.T) {
	fast, reference := newCatalogFixture(t, false), newCatalogFixture(t, false)
	rng := rand.New(rand.NewSource(71823))
	rows := make([]Candidate, 40)
	for n := range rows {
		rows[n] = catalogCandidate(int64(n+1), fmt.Sprintf("http://host-%d.test/path-%d", n%4, n), n%7)
	}
	for step := 0; step < 240; step++ {
		n := rng.Intn(len(rows))
		c := rows[n]
		c.Request.Depth = rng.Intn(12)
		c.Repeated = rng.Intn(2) == 0
		c.Request.Attempt = rng.Intn(2)
		c.State = []string{"pending", "pending", "reserved", "dispatched"}[rng.Intn(4)]
		rows[n] = c
		require.NoError(t, fast.db.Update(func(tx *badger.Txn) error { return fast.put(tx, c, 100) }))
		require.NoError(t, reference.db.Update(func(tx *badger.Txn) error { return reference.putBatch(tx, []Candidate{c}, 100) }))
		if step%13 == 0 {
			until := int64(0)
			if step%26 == 0 {
				until = 200
			}
			for _, m := range []*originCatalogModel{fast, reference} {
				require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, c.Request.URI, until, 100) }))
			}
		}
		require.Equal(t, catalogState(t, reference), catalogState(t, fast), "mutation %d", step)
	}
}

func TestOriginCatalogPointLookupPreservesLegacyAndCollisionBuckets(t *testing.T) {
	m := newCatalogFixture(t, false)
	m.hash = func([]byte) [32]byte { return [32]byte{8} }
	a, b := catalogCandidate(1, "http://first.test/", 0), catalogCandidate(2, "http://second.test/", 0)
	putCatalog(t, m, a)
	putCatalog(t, m, b)
	for _, legacy := range []bool{false, true} {
		require.NoError(t, m.db.Update(func(tx *badger.Txn) error {
			if legacy {
				sum := m.hash(nil)
				if err := tx.Set(append([]byte("mc/hash-fence/"), sum[:]...), []byte{1}); err != nil {
					return err
				}
			}
			for _, c := range []Candidate{a, b} {
				id, err := m.exactID(tx, c.Request.URI)
				if err != nil {
					return err
				}
				require.EqualValues(t, c.Sequence, id)
			}
			return nil
		}))
	}
	require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.remove(tx, b.Request.URI, 100) }))
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		id, err := m.exactID(tx, a.Request.URI)
		require.EqualValues(t, 1, id)
		return err
	}))
}
