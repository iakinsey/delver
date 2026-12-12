package frontier

import (
	"context"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeTerminalRestoreKeepsExactRetentionFutureAndDeliveryPrecedence(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir(), Retention: Retention{CompletedFor: Lifetime(time.Hour), FailedFor: Lifetime(2 * time.Hour), DedupFor: Lifetime(3 * time.Hour), CleanupInterval: Lifetime(time.Minute), CleanupBatchSize: 128}, RevisitAfter: Lifetime(time.Hour)}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://owned.test/page"}))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	owned := message.FetcherRequest{URI: "http://owned.test/page", RequestID: "current-request", FrontierGeneration: "current-generation"}
	require.NoError(t, source.RestoreNativeDelivery(ctx, "job", "delivery", owned))
	anchor := time.Now().Add(-10 * time.Minute).UnixNano()
	due := time.Now().Add(2 * time.Hour).UnixNano()
	rows := []NativeTerminalRestore{
		{Request: message.FetcherRequest{URI: "http://completed.test/page", Depth: 4, Hops: 2, RequestID: "completed-request"}, RetentionFrom: anchor, FutureDue: due, Origins: []int64{7, 13}, NormalPinned: true},
		{Request: message.FetcherRequest{URI: "http://failed.test/page"}, RetentionFrom: anchor, Failed: true, DetailsExpired: true},
		{Request: message.FetcherRequest{URI: "http://future.test/page", Depth: 5, Hops: 3, RequestID: "future-request"}, FutureOnly: true, FutureDue: due, Origins: []int64{7}},
		{Request: owned, RetentionFrom: anchor, Failed: true, FutureDue: due},
	}
	for replay := 0; replay < 2; replay++ {
		require.NoError(t, source.RestoreNativeTerminals(ctx, "job", "page", rows))
	}
	page, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	got := map[string]Candidate{}
	for _, row := range page.Records {
		got[row.Candidate.Request.URI] = row.Candidate
	}
	require.Len(t, got, 3, "future-only work must not fabricate a completed primary record")
	completed := got[rows[0].Request.URI]
	require.Equal(t, anchor, completed.Terminal)
	require.Equal(t, "completed", completed.State)
	require.Equal(t, 4, completed.Request.Depth)
	require.Equal(t, []int64{7, 13}, completed.Origins)
	require.True(t, completed.NormalPinned)
	require.Equal(t, "dedup", got[rows[1].Request.URI].State)
	require.Zero(t, got[owned.URI].Terminal, "terminal replay retired a restored delivery")
	require.Equal(t, owned.RequestID, got[owned.URI].Request.RequestID)
	future, err := source.ReadRevisitMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, future.Records, 2)
	for _, row := range future.Records {
		require.Equal(t, due, row.Due)
		require.NotEqual(t, owned.URI, row.Request.URI)
	}
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		_, e := tx.Get([]byte(expiry(retentionDeadline(anchor, params.Retention.CompletedFor), "detail", rows[0].Request.URI)))
		require.NoError(t, e)
		_, e = tx.Get([]byte(expiry(retentionDeadline(anchor, params.Retention.DedupFor), "dedup", rows[0].Request.URI)))
		require.NoError(t, e)
		_, e = tx.Get([]byte(expiry(retentionDeadline(anchor, params.Retention.FailedFor), "detail", rows[1].Request.URI)))
		require.ErrorIs(t, e, badger.ErrKeyNotFound)
		return nil
	}))
	rows[0].FutureDue++
	require.Error(t, source.RestoreNativeTerminals(ctx, "job", "page", rows), "changed replay was accepted")
}

func TestNativeTerminalRestoreExpiredFactsRemoveStaleLegacyOwnership(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	s, err := OpenStore(params)
	require.NoError(t, err)
	uri := "http://expired.test/page"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	row := NativeTerminalRestore{Request: message.FetcherRequest{URI: uri}, DetailsExpired: true, DedupExpired: true}
	require.NoError(t, source.RestoreNativeTerminals(ctx, "job", "expired", []NativeTerminalRestore{row}))
	page, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	require.Empty(t, page.Records)
	counts, err := source.store.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["pending_and_active"])
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, source.RestoreNativeTerminals(canceled, "job", "cancelled", []NativeTerminalRestore{row}), context.Canceled)
}
