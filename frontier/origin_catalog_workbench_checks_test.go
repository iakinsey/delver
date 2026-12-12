package frontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestOriginCatalogWorkbenchInvalidatesCommittedChangesAndRechecksCapacity(t *testing.T) {
	m := newCatalogFixture(t, false)
	m.workbench = &catalogWorkbench{}
	putCatalog(t, m, catalogCandidate(1, "http://a.test/", 3))
	putCatalog(t, m, catalogCandidate(2, "http://b.test/", 1))
	for n := 0; n < 3; n++ {
		require.Equal(t, []int64{1, 2}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
	}
	putCatalog(t, m, catalogCandidate(3, "http://a.test/better", 0))
	require.Equal(t, []int64{2, 3}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
	rows, _, e := m.candidates(context.Background(), "host_diverse", 0, 100, 24, 4096, func(origin string) bool { return origin != "http://a.test" })
	require.NoError(t, e)
	require.Equal(t, []int64{2}, catalogSortedIDs(rows))
	require.Equal(t, []int64{2, 3}, catalogSortedIDs(readCatalog(t, m, 0, 100)))
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		with, _, e := m.candidates(context.Background(), strategy, 0, 100, 24, 4096, nil)
		require.NoError(t, e)
		m.workbench = nil
		without, _, e := m.candidates(context.Background(), strategy, 0, 100, 24, 4096, nil)
		require.NoError(t, e)
		require.Equal(t, without, with)
		m.workbench = &catalogWorkbench{}
	}
}

func TestOriginCatalogBoundedContinuationReachesReadyWorkBehindBusyOrigins(t *testing.T) {
	for _, cache := range []bool{false, true} {
		m := newCatalogFixture(t, false)
		if cache {
			m.workbench = &catalogWorkbench{}
		}
		rows := make([]Candidate, 100)
		for n := range rows {
			rows[n] = catalogCandidate(int64(n+1), fmt.Sprintf("http://site-%03d.test/", n), 0)
		}
		require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.putBatch(tx, rows, 100) }))
		position := &catalogScanPosition{}
		found := []Candidate{}
		for pass := 0; pass < 20; pass++ {
			page, examined, err := m.window(context.Background(), "host_diverse", 0, 100, 1, 7, func(origin string) int {
				if origin == "http://site-099.test" {
					return 1
				}
				return 0
			}, position)
			require.NoError(t, err)
			require.LessOrEqual(t, examined, 7)
			found = append(found, page...)
			if position.Complete {
				break
			}
		}
		require.True(t, position.Complete)
		require.Equal(t, []int64{100}, catalogSortedIDs(found))
		// Reusing the cache after a gapped continuation must restore the full
		// directory when capacity changes, rather than caching just its suffix.
		all, _, err := m.candidates(context.Background(), "host_diverse", 0, 100, 128, 4096, nil)
		require.NoError(t, err)
		require.Len(t, all, 100)
	}
}

func TestOriginCatalogWorkbenchFallsBackBeyondCacheAndHonorsByteBudget(t *testing.T) {
	m := newCatalogFixture(t, false)
	m.workbench = &catalogWorkbench{}
	for start := 0; start < 4200; start += 128 {
		require.NoError(t, m.db.Update(func(tx *badger.Txn) error {
			for n := start; n < min(start+128, 4200); n++ {
				if e := m.put(tx, catalogCandidate(int64(n+1), fmt.Sprintf("http://origin-%05d.test/", n), 0), 100); e != nil {
					return e
				}
			}
			return nil
		}))
	}
	for n := 0; n < 2; n++ {
		rows, _, e := m.candidates(context.Background(), "host_diverse", 0, 100, 4200, 5000, nil)
		require.NoError(t, e)
		require.Len(t, rows, 4200)
		require.Len(t, m.workbench.entries, 4096)
		require.LessOrEqual(t, m.workbench.bytes, 64<<20)
	}
	require.NoError(t, m.db.View(func(tx *badger.Txn) error {
		prefix := catalogReadyPrefix(0, 'h')
		cache := &catalogWorkbench{version: tx.ReadTs(), prefix: string(prefix), bytes: (64 << 20) - 1}
		d := newCatalogDirectory(tx, prefix, cache)
		defer d.close()
		_, ok, e := d.peek()
		require.NoError(t, e)
		require.True(t, ok)
		require.Empty(t, cache.entries)
		require.True(t, d.overflow)
		return nil
	}))
}
