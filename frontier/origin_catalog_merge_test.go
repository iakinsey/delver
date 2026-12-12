package frontier

import (
	"context"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestOriginCatalogMergedStreamsPreserveTraversalAndSharedCredits(t *testing.T) {
	for _, retry := range []bool{false, true} {
		m := newCatalogFixture(t, false)
		m.mergeRepeated = true
		rows := []Candidate{
			catalogCandidate(1, "http://a.test/deep", 4), catalogCandidate(2, "http://a.test/shallow", 0),
			catalogCandidate(3, "http://a.test/middle", 2), catalogCandidate(4, "http://b.test/first", 1),
			catalogCandidate(5, "http://b.test/second", 3),
		}
		for n := range rows {
			rows[n].Repeated = n%2 == 1
			if retry {
				rows[n].Request.Attempt = 1
			}
			putCatalog(t, m, rows[n])
		}
		class := byte(0)
		if retry {
			class = 2
		}
		for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse"} {
			got, _, err := m.window(context.Background(), strategy, class, 100, 10, 128, func(string) int { return 2 })
			require.NoError(t, err)
			ids := []int64{}
			for _, c := range got {
				ids = append(ids, c.Sequence)
			}
			want := map[string][]int64{"breadth_first": {2, 4, 3, 5}, "depth_first": {1, 5, 3, 4}, "host_diverse": {2, 4}}[strategy]
			if retry {
				want = []int64{1, 2, 4, 5}
			}
			require.Equal(t, want, ids, "retry=%v strategy=%s", retry, strategy)
		}
	}
}

func TestNativeOriginObserveMergesExistingRepeatedWork(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	activateOriginFixture(t, s)
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		m := originCatalogModel{db: s.db}
		for n := 0; n < 12; n++ {
			c := catalogCandidate(int64(n+1), originProbeURI(n, "mixed", n), 11-n)
			c.Repeated = n%2 == 1
			if err := m.put(tx, c, 100); err != nil {
				return err
			}
		}
		return nil
	}))
	page, err := s.ScanOriginPublicationCandidates(context.Background(), "breadth_first", "", ScanCursor{}, 4, 4, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 4)
	for n, c := range page.Candidates {
		require.EqualValues(t, 12-n, c.Sequence)
		require.False(t, c.Repeated)
	}
}
