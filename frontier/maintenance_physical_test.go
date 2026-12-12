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

func TestMaintenanceBoundsDeletedRangesAndRestoresCursors(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	params := StoreParams{Path: t.TempDir(), RepeatedPages: &settings}
	s, err := OpenStore(params)
	require.NoError(t, err)
	keys := []string{}
	for n := 0; n < 64; n++ {
		keys = append(keys, fmt.Sprintf("discovery/%064x/00000000", n), fmt.Sprintf("trap/staged/site-%03d/staged/%064x/00000000", n, n), fmt.Sprintf("trap/parked/site-%03d/%020d/http://past.test/%d", n, n, n))
	}
	for _, deleted := range []bool{false, true} {
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			for _, key := range keys {
				if deleted {
					if err := tx.Delete([]byte(key)); err != nil {
						return err
					}
				} else if err := tx.Set([]byte(key), []byte("0")); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		var state RepeatedRouting
		if err := read(tx, "repeated/routing", &state); err != nil {
			return err
		}
		for _, key := range []string{"meta/park_cursor", "meta/parked_staged_cursor"} {
			if err := write(tx, key, ""); err != nil {
				return err
			}
		}
		state.Phase = "chunks"
		state.Epoch = state.Target
		return write(tx, "repeated/routing", state)
	}))
	require.NoError(t, s.MaintainRepeatedRouting(ctx, 1))
	require.NoError(t, s.DrainParked(ctx, 1))
	var routing RepeatedRouting
	cursors := map[string]string{}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		if err := read(tx, "repeated/routing", &routing); err != nil {
			return err
		}
		for _, key := range []string{"meta/park_cursor", "meta/parked_staged_cursor"} {
			var cursor string
			if err := read(tx, key, &cursor); err != nil {
				return err
			}
			cursors[key] = cursor
		}
		return nil
	}))
	require.Equal(t, "chunks", routing.Phase, "one pass must not silently scan every deleted receipt")
	require.Equal(t, keys[0], routing.Cursor)
	for _, cursor := range cursors {
		require.NotEmpty(t, cursor, "bounded parked scans must retain physical progress")
	}
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		for key, expected := range cursors {
			var cursor string
			if err := read(tx, key, &cursor); err != nil {
				return err
			}
			require.Equal(t, expected, cursor)
		}
		var restored RepeatedRouting
		if err := read(tx, "repeated/routing", &restored); err != nil {
			return err
		}
		require.Equal(t, routing.Cursor, restored.Cursor)
		return nil
	}))
	for n := 0; n < 70; n++ {
		require.NoError(t, s.MaintainRepeatedRouting(ctx, 1))
		require.NoError(t, s.DrainParked(ctx, 1))
	}
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["pending_and_active"])
	require.Zero(t, counts["deferred_discoveries"])
	require.Zero(t, counts["trap_parked"])
	require.NoError(t, s.StageDiscovery(ctx, "fresh", []message.FetcherRequest{{URI: "https://ready.test/"}}))
	_, err = s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	rows, err := s.Candidates(ctx, "breadth_first", "", 8)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "https://ready.test/", rows[0].Request.URI)
}
