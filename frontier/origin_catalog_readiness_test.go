package frontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

// A bounded pass must reach the ready origin without walking every cooling
// origin head. None of the cooling URLs may consume the URL decoding budget.
func TestOriginCatalogDelayedDirectorySkipsCoolingPrefixes(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			m := newCatalogFixture(t, false)
			const count = 512
			ready := count - 1
			if strategy == "depth_first" {
				ready = 0
			}
			for start := 0; start < count; start += 128 {
				rows := make([]Candidate, 0, 128)
				for n := start; n < start+128; n++ {
					rows = append(rows, catalogCandidate(int64(n+1), fmt.Sprintf("http://site-%04d.test/", n), 0))
				}
				require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.putBatch(tx, rows, 100) }))
			}
			for n := 0; n < count; n++ {
				if n != ready {
					require.NoError(t, m.db.Update(func(tx *badger.Txn) error {
						return m.cool(tx, fmt.Sprintf("http://site-%04d.test/", n), 200, 100)
					}))
				}
			}
			version := m.db.MaxVersion()
			position := &catalogScanPosition{}
			rows, examined, err := m.window(context.Background(), strategy, 0, 100, 1, 8, nil, position)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.EqualValues(t, ready+1, rows[0].Sequence)
			require.LessOrEqual(t, examined, 8)
			require.Positive(t, position.Cooling)
			require.Equal(t, version, m.db.MaxVersion(), "readiness queries must not commit")
		})
	}
}

func TestOriginCatalogReadinessCacheExpiresWithoutACommit(t *testing.T) {
	m := newCatalogFixture(t, false)
	m.workbench = &catalogWorkbench{}
	for n := 0; n < 4; n++ {
		uri := fmt.Sprintf("http://cache-%d.test/", n)
		putCatalog(t, m, catalogCandidate(int64(n+1), uri, 0))
		require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.cool(tx, uri, 200, 100) }))
	}
	version := m.db.MaxVersion()
	for _, clock := range []int64{100, 150, 200, 250, 150, 200} {
		rows, _, err := m.candidates(context.Background(), "host_diverse", 0, clock, 16, 128, nil)
		require.NoError(t, err)
		want := 4
		if clock < 200 {
			want = 0
		}
		require.Len(t, rows, want)
	}
	require.Equal(t, version, m.db.MaxVersion())
}
