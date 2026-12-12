package frontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryTombstoneBudgetAndRestart(t *testing.T) {
	ctx := context.Background()
	r := repetition.Default()
	p := StoreParams{Path: t.TempDir(), RepeatedPages: &r}
	s, err := OpenStore(p)
	require.NoError(t, err)
	require.NoError(t, s.StageDiscovery(ctx, "eligible", []message.FetcherRequest{{URI: "http://ready.test/"}}))
	for _, deleted := range []bool{false, true} {
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			for class := 0; class < 2; class++ {
				for n := 0; n < 64; n++ {
					key := []byte(fmt.Sprintf("repeated/ready/%d/%064x/00000000", class, n))
					var err error
					if deleted {
						err = tx.Delete(key)
					} else {
						err = tx.Set(key, nil)
					}
					if err != nil {
						return err
					}
				}
			}
			return nil
		}))
	}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		rows, ready, err := s.repeatedDiscoveryWindow(tx, 8)
		require.NoError(t, err)
		require.True(t, ready)
		require.Len(t, rows, 2)
		for _, e := range rows {
			require.True(t, e.routeOnly)
			require.True(t, e.stale)
			require.Empty(t, e.key)
		}
		return nil
	}))
	_, err = s.DrainDiscovery(ctx, 8)
	require.NoError(t, err)
	var before [2]string
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		for c := range before {
			if err := repeatedRead(tx, fmt.Sprintf("repeated/stage_cursor/%d", c), &before[c]); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NotEmpty(t, before[0])
	require.NotEmpty(t, before[1])
	require.NoError(t, s.Close())
	s, err = OpenStore(p)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		for c := range before {
			var cursor string
			require.NoError(t, repeatedRead(tx, fmt.Sprintf("repeated/stage_cursor/%d", c), &cursor))
			require.Equal(t, before[c], cursor)
		}
		return nil
	}))
	for pass := 0; pass < 80; pass++ {
		_, err = s.DrainDiscovery(ctx, 8)
		require.NoError(t, err)
		stats, err := s.Counts()
		require.NoError(t, err)
		if stats["deferred_discoveries"] == 0 {
			break
		}
	}
	var candidate Candidate
	require.NoError(t, s.view(func(tx *badger.Txn) error { return read(tx, "u/http://ready.test/", &candidate) }))
	require.Equal(t, "pending", candidate.State)
	stats, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 0, stats["deferred_discoveries"])
}

func TestPhysicalScanDoesNotResurrectDeletedVersions(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			p := StoreParams{Path: t.TempDir()}
			if repeated {
				r := repetition.Default()
				p.RepeatedPages = &r
			}
			s, err := OpenStore(p)
			require.NoError(t, err)
			defer s.Close()
			ctx := context.Background()
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://gone.test/"}))
			c, err := s.Candidates(ctx, "breadth_first", "", 1)
			require.NoError(t, err)
			require.Len(t, c, 1)
			reserved, err := s.Reserve(ctx, c[0])
			require.NoError(t, err)
			require.NoError(t, s.Published(reserved))
			require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}))
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://live.test/"}))
			for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
				cursor := ScanCursor{}
				found := false
				for pass := 0; pass < 20; pass++ {
					page, err := s.ScanCandidates(ctx, strategy, cursor, 1)
					require.NoError(t, err)
					require.LessOrEqual(t, page.Inspected, 1)
					for _, row := range page.Candidates {
						require.Equal(t, "http://live.test/", row.Request.URI)
						found = true
					}
					if page.Complete {
						break
					}
					cursor = page.Cursor
				}
				require.True(t, found)
			}
		})
	}
}

func TestRoutingDoesNotManufactureAbsentClassTombstones(t *testing.T) {
	r := repetition.Default()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &r})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	require.NoError(t, s.StageDiscovery(ctx, "normal-only", []message.FetcherRequest{{URI: "http://normal.test/"}}))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.AllVersions = true
		opts.PrefetchValues = false
		opts.Prefix = []byte("repeated/ready/1/")
		it := tx.NewIterator(opts)
		defer it.Close()
		it.Rewind()
		require.False(t, it.ValidForPrefix(opts.Prefix), "normal staging created a deleted repeated-class key")
		return nil
	}))
}
