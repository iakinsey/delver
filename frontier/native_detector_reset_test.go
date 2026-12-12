package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

func TestNativeDetectorResetIsBoundedAndRetainsSourceIdentities(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	store, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, store.update(func(tx *badger.Txn) error {
		for _, prefix := range nativeRetiredDetectorPrefixes {
			for n := 0; n < 17; n++ {
				if err := write(tx, fmt.Sprintf("%s%03d", prefix, n), true); err != nil {
					return err
				}
			}
		}
		if err := write(tx, "repeated/source/00000000000000000042", repeatedPage{ID: 42, URI: "https://source.test/page"}); err != nil {
			return err
		}
		if err := write(tx, "repeated/source_sequence", int64(42)); err != nil {
			return err
		}
		return write(tx, "repeated/coverage/eligible", int64(123))
	}))
	require.NoError(t, store.Close())
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	source.SetProtection(policy)
	found, err := source.HasRetiredDetectorState(ctx)
	require.NoError(t, err)
	require.True(t, found)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, _, err = source.ResetNativeDetectorState(cancelled, "", 7)
	require.ErrorIs(t, err, context.Canceled)
	cursor := ""
	total := 0
	for turn := 0; ; turn++ {
		next, n, done, err := source.ResetNativeDetectorState(ctx, cursor, 7)
		require.NoError(t, err)
		require.LessOrEqual(t, n, 7)
		total += n
		// Lose the first cursor after commit, then reopen the owner. A deleted
		// seek key must remain valid and unrelated source IDs must survive.
		if turn == 0 {
			require.NoError(t, source.Close())
			source, err = OpenMigrationSource(params)
			require.NoError(t, err)
			source.SetProtection(policy)
			continue
		}
		cursor = next
		if done {
			break
		}
		require.Less(t, turn, 100)
	}
	defer source.Close()
	require.Equal(t, 17*len(nativeRetiredDetectorPrefixes), total)
	found, err = source.HasRetiredDetectorState(ctx)
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var page repeatedPage
		require.NoError(t, read(tx, "repeated/source/00000000000000000042", &page))
		require.EqualValues(t, 42, page.ID)
		var sequence, coverage int64
		require.NoError(t, read(tx, "repeated/source_sequence", &sequence))
		require.EqualValues(t, 42, sequence)
		require.NoError(t, read(tx, "repeated/coverage/eligible", &coverage))
		require.EqualValues(t, 123, coverage)
		return nil
	}))
}
