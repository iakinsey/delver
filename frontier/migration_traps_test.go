package frontier

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestRetiredTrapRestorationRejoinsBoundedStagingWithoutResurrection(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	p := StoreParams{Path: filepath.Join(root, "frontier")}
	s, err := OpenStore(p)
	require.NoError(t, err)
	s.SetProtection(policy)
	requests := []message.FetcherRequest{
		{URI: "https://restored.test/page", Depth: 7, Hops: 2},
		{URI: "https://excluded.test/page", Depth: 8},
		{URI: "https://restricted.test/page", Depth: 9},
	}
	require.NoError(t, s.StageDiscovery(ctx, "saved-analysis", requests))
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for _, host := range []string{"restored.test", "excluded.test", "restricted.test"} {
			if err := write(tx, "trap/blocked/"+host, TrapDecision{Site: host}); err != nil {
				return err
			}
		}
		return nil
	}))
	page, err := s.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, page.Entries, 3)
	require.NoError(t, s.AckStagedMigrationPage(ctx, page))
	require.NoError(t, s.Close())
	cold, err := OpenMigrationSource(p)
	require.NoError(t, err)
	cold.SetProtection(policy)
	defer cold.Close()
	require.NoError(t, cold.RestoreTrap(ctx, "restored.test"))
	require.NoError(t, cold.RestoreTrap(ctx, "restricted.test"))
	_, err = policy.Trigger("https://restricted.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	for n := 0; n < 8; n++ {
		require.NoError(t, cold.DrainRestoredDiscoveries(ctx, 1))
	}
	page, err = cold.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, requests[0], page.Entries[0].Request)
	require.NoError(t, cold.AckStagedMigrationPage(ctx, page))
	require.NoError(t, cold.Close())
	cold, err = OpenMigrationSource(p)
	require.NoError(t, err)
	cold.SetProtection(policy)
	defer cold.Close()
	for n := 0; n < 8; n++ {
		require.NoError(t, cold.DrainRestoredDiscoveries(ctx, 1))
	}
	page, err = cold.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, err)
	require.Empty(t, page.Entries, "restart replay recreated transferred or restricted discoveries")
	counts, err := cold.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["trap_parked"])
}

func TestTrapMigrationPagesPreserveDecisionsExemptionsAndDeletedCursors(t *testing.T) {
	ctx := context.Background()
	p := StoreParams{Path: t.TempDir()}
	s, err := OpenStore(p)
	require.NoError(t, err)
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for key, value := range map[string]interface{}{
			"trap/allow/exempt.test":       true,
			"trap/band/not-an-observation": "skip this namespace",
			"trap/blocked/a.test":          TrapDecision{Site: "a.test", Reason: "repeated_structure_and_discovery_with_low_novelty"},
			"trap/blocked/b.test":          TrapDecision{Site: "b.test", Reason: gatewayReason, Family: "family"},
			"trap/gateway/family":          GatewayCluster{Members: 3, Destination: "https://destination.test/"},
		} {
			if err := write(tx, key, value); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(p)
	require.NoError(t, err)
	defer source.Close()
	first, err := source.ReadTrapMigrationPage(ctx, "", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"exempt.test"}, first.Allowed)
	require.Equal(t, 1, first.Scanned)
	require.False(t, first.Done)
	require.NoError(t, source.store.update(func(tx *badger.Txn) error { return tx.Delete([]byte("trap/allow/exempt.test")) }))
	second, err := source.ReadTrapMigrationPage(ctx, first.Cursor, 1)
	require.NoError(t, err)
	require.Len(t, second.Decisions, 1)
	require.Equal(t, "a.test", second.Decisions[0].Site)
	third, err := source.ReadTrapMigrationPage(ctx, second.Cursor, 1)
	require.NoError(t, err)
	require.Len(t, third.Decisions, 1)
	require.Equal(t, 3, third.Decisions[0].Sites)
	require.Equal(t, "https://destination.test/", third.Decisions[0].Gateway.Destination)
	last, err := source.ReadTrapMigrationPage(ctx, third.Cursor, 128)
	require.NoError(t, err)
	require.True(t, last.Done)
	require.Zero(t, last.Scanned)
	_, err = source.ReadTrapMigrationPage(ctx, "invalid", 128)
	require.Error(t, err)
	_, err = source.ReadTrapMigrationPage(ctx, hex.EncodeToString([]byte("trap/family/unrelated")), 128)
	require.Error(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = source.ReadTrapMigrationPage(cancelled, "", 128)
	require.ErrorIs(t, err, context.Canceled)
}
