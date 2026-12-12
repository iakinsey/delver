package frontier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeFutureResetBoundedResumeAndCancellation(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	initial, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, initial.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer func() { _ = source.Close() }()
	due := time.Now().Add(time.Hour).UnixNano()
	require.NoError(t, source.store.update(func(tx *badger.Txn) error {
		for n := 0; n < 260; n++ {
			uri := fmt.Sprintf("http://fixture.test/%03d", n)
			if e := write(tx, revisitKey(due, uri), revisitEntry{FetcherRequest: message.FetcherRequest{URI: uri}}); e != nil {
				return e
			}
		}
		return write(tx, "unrelated-proof", "preserved")
	}))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, scanned, _, err := source.ResetNativeScheduledRevisits(cancelled, "", 128)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, scanned)
	cursor, count, done, err := source.ResetNativeScheduledRevisits(ctx, "", 128)
	require.NoError(t, err)
	require.Equal(t, 128, count)
	require.False(t, done)
	// The cursor key itself has been deleted. Both replaying the prior pass and
	// resuming after that deleted key must remain safe.
	next, count, done, err := source.ResetNativeScheduledRevisits(ctx, cursor, 128)
	require.NoError(t, err)
	require.Equal(t, 128, count)
	require.False(t, done)
	require.NoError(t, source.Close())
	source, err = OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	_, count, done, err = source.ResetNativeScheduledRevisits(ctx, next, 128)
	require.NoError(t, err)
	require.Equal(t, 4, count)
	require.True(t, done)
	_, count, done, err = source.ResetNativeScheduledRevisits(ctx, "", 128)
	require.NoError(t, err)
	require.Zero(t, count)
	require.True(t, done)
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		_, e := tx.Get([]byte("unrelated-proof"))
		return e
	}))
	for _, limit := range []int{0, 129} {
		_, _, _, e := source.ResetNativeScheduledRevisits(ctx, "", limit)
		require.Error(t, e)
	}
	_, _, _, err = source.ResetNativeScheduledRevisits(ctx, "00", 128)
	require.Error(t, err)
}
