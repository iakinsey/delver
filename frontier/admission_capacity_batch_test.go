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

func TestSaturatedSiteDoesNotDisableKnownPathBatch(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: t.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 1}
			if repeated {
				p := repetition.Default()
				params.RepeatedPages = &p
			}
			s, err := OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://full.test/old"}))
			rows := []message.FetcherRequest{{URI: "http://full.test/new", Depth: 1}}
			for i := 0; i < 127; i++ {
				uri := fmt.Sprintf("http://known-%03d.test/page", i)
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 5}))
				rows = append(rows, message.FetcherRequest{URI: uri, Depth: 1})
			}
			require.NoError(t, s.StageDiscovery(ctx, "mixed-capacity", rows))
			before := s.db.MaxVersion()
			n, err := s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, 127, n)
			t.Logf("commits=%d for 127 better paths beside a capacity-deferred record", s.db.MaxVersion()-before)
			require.LessOrEqual(t, s.db.MaxVersion()-before, uint64(2))
			var full Candidate
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				for _, r := range rows[1:] {
					var c Candidate
					if err := read(tx, "u/"+r.URI, &c); err != nil {
						return err
					}
					require.Equal(t, 1, c.Request.Depth)
				}
				return read(tx, "u/http://full.test/old", &full)
			}))
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 128, counts["pending_and_active"])
			require.EqualValues(t, 1, counts["deferred_discoveries"])
			require.NoError(t, s.StageDiscovery(ctx, "mixed-capacity", rows))
			reserved, err := s.Reserve(ctx, full)
			require.NoError(t, err)
			require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}))
			n, err = s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, 1, n, "deferred work did not resume after site capacity cleared")
			counts, err = s.Counts()
			require.NoError(t, err)
			require.Zero(t, counts["deferred_discoveries"])
			require.EqualValues(t, 128, counts["pending_and_active"])
		})
	}
}

func TestAdmissionWindowRetainsDuplicateProvenanceAndProjectedCapacity(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	s.params.MaxPendingPerOrigin = 1
	confirmRepeatedFixture(t, s)
	maintainRepeated(t, s)
	rows := []discoveryEntry{
		{key: "first", host: "new.test", request: message.FetcherRequest{URI: "http://new.test/page", Depth: 5, Origin: "http://mirror-0.test/"}},
		{key: "deferred", host: "new.test", request: message.FetcherRequest{URI: "http://new.test/other", Depth: 1}},
		{key: "normal", host: "new.test", request: message.FetcherRequest{URI: "http://new.test/page", Depth: 1}},
	}
	selected, end := capacityAdmissionWindow(rows, map[string]int{"new.test": 1}, 1, map[string]bool{})
	require.Equal(t, len(rows), end)
	require.Len(t, selected, 2)
	require.Equal(t, "first", selected[0].key)
	require.Equal(t, "normal", selected[1].key)
	committed, err := s.batchAdmissions(ctx, selected)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"first": true, "normal": false}, committed)
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var c Candidate
		if err := read(tx, "u/http://new.test/page", &c); err != nil {
			return err
		}
		require.Equal(t, 1, c.Request.Depth)
		require.True(t, c.NormalPinned)
		require.False(t, c.Repeated)
		_, err := tx.Get([]byte("u/http://new.test/other"))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["pending_and_active"])
}

func TestAdmissionBatchDefersSiteFilledWithinWindow(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 32, MaxPendingPerOrigin: 1})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://known.test/page", Depth: 5}))
	rows := []message.FetcherRequest{
		{URI: "http://fresh.test/first", Depth: 2},
		{URI: "http://fresh.test/second", Depth: 1},
		{URI: "http://known.test/page", Depth: 1},
	}
	require.NoError(t, s.StageDiscovery(ctx, "projected-capacity", rows))
	before := s.db.MaxVersion()
	n, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.EqualValues(t, 1, s.db.MaxVersion()-before)
	var first Candidate
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var known Candidate
		if err := read(tx, "u/http://known.test/page", &known); err != nil {
			return err
		}
		require.Equal(t, 1, known.Request.Depth)
		return read(tx, "u/http://fresh.test/first", &first)
	}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["pending_and_active"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
	reserved, err := s.Reserve(ctx, first)
	require.NoError(t, err)
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}))
	n, err = s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["deferred_discoveries"])
	require.EqualValues(t, 2, counts["pending_and_active"])
}
