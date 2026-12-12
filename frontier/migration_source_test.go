package frontier

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestMigrationDestinationInitializesWithoutStartingLegacySelector(t *testing.T) {
	params := StoreParams{Path: filepath.Join(t.TempDir(), "fresh-reverse-destination")}
	_, err := OpenMigrationSource(params)
	require.ErrorIs(t, err, os.ErrNotExist)
	destination, err := OpenMigrationDestination(params)
	require.NoError(t, err)
	require.True(t, destination.store.migrationOnly)
	require.Nil(t, destination.store.originViews.current)
	require.NoError(t, destination.ReconcileNativeVisited(context.Background(), []string{"https://restored.test/"}))
	require.NoError(t, destination.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	page, err := source.ReadPrimaryMigrationPage(context.Background(), "", 128)
	require.NoError(t, err)
	require.Len(t, page.Records, 1)
	require.Equal(t, "https://restored.test/", page.Records[0].Candidate.Request.URI)
}

func TestMigrationSourceDoesNotRebuildLegacyIndexesAndOwnsCleanup(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	s, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://current.test/"}))
	require.NoError(t, s.StageDiscovery(ctx, "legacy-delivery", []message.FetcherRequest{{URI: "https://old.test/"}, {URI: "https://unrelated.test/"}}))
	rows, _, e := s.Pending(ctx, "", 128)
	require.NoError(t, e)
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return tx.Delete([]byte(index(rows[0]))) }))
	require.NoError(t, s.Close())
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	defer source.Close()
	require.True(t, source.store.migrationOnly)
	require.Nil(t, source.store.originViews.current)
	page, e := source.ReadPrimaryMigrationPage(ctx, "", 128)
	require.NoError(t, e)
	require.Len(t, page.Records, 1)
	require.NoError(t, source.store.db.View(func(tx *badger.Txn) error {
		_, e := tx.Get([]byte(index(rows[0])))
		require.ErrorIs(t, e, badger.ErrKeyNotFound)
		return nil
	}))
	counts, e := source.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 2, counts["deferred_discoveries"])
	require.NotContains(t, counts, "pending_and_active")
	match := func(uri string) bool { return strings.Contains(uri, "old.test") }
	require.NoError(t, source.PurgeMatching(ctx, match))
	require.NoError(t, source.VerifyNoMatches(ctx, match))
	staged, e := source.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, e)
	require.Len(t, staged.Entries, 1)
	require.NoError(t, source.AckStagedMigrationPage(ctx, staged))
	counts, e = source.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["deferred_discoveries"])
	_, e = OpenMigrationSource(StoreParams{Path: filepath.Join(t.TempDir(), "absent")})
	require.Error(t, e)
}

func TestMigrationSourceReclamationHonorsCadenceWithoutRebuildingSelector(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://pending.test/"}))
	pending, _, err := s.Pending(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	missing := index(pending[0])
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return tx.Delete([]byte(missing)) }))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	worked, err := source.ReclaimObsolete(ctx, time.Now())
	require.NoError(t, err)
	require.True(t, worked)
	stats := source.ReclamationStats()
	require.EqualValues(t, 1, stats.Passes)
	worked, err = source.ReclaimObsolete(ctx, time.Now())
	require.NoError(t, err)
	require.False(t, worked)
	require.Equal(t, stats.Passes, source.ReclamationStats().Passes)
	require.Nil(t, source.store.originViews.current)
	require.NoError(t, source.store.db.View(func(tx *badger.Txn) error {
		_, err := tx.Get([]byte(missing))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = source.ReclaimObsolete(canceled, time.Now())
	require.ErrorIs(t, err, context.Canceled)
}
