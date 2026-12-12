package frontier

import (
	"context"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeDispatchRestorePreservesBudgetAfterActivationAndRestart(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir(), MaxDispatches: 5}
	store, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, store.Admit(ctx, message.FetcherRequest{URI: "http://fixture.test/page"}))
	require.NoError(t, store.update(func(tx *badger.Txn) error { return write(tx, "meta/dispatched", 2) }))
	require.NoError(t, store.Close())
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	for n := 0; n < 2; n++ {
		require.NoError(t, source.RestoreNativeDispatchCount(ctx, "restore", 5))
	}
	require.Error(t, source.RestoreNativeDispatchCount(ctx, "restore", 6))
	require.Error(t, source.RestoreNativeDispatchCount(ctx, "changed", 1))
	require.NoError(t, source.Close())
	store, e = OpenStore(params)
	require.NoError(t, e)
	defer store.Close()
	counts, e := store.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 5, counts["dispatched"])
	pending, _, e := store.Pending(ctx, "", 1)
	require.NoError(t, e)
	require.Len(t, pending, 1)
	_, e = store.Reserve(ctx, pending[0])
	require.ErrorIs(t, e, ErrDispatchBudget)
}
