package frontier

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestStagedMigrationCommitBoundaryReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, e := OpenStore(StoreParams{Path: root})
	require.NoError(t, e)
	requests := make([]message.FetcherRequest, 260)
	for n := range requests {
		requests[n] = message.FetcherRequest{URI: fmt.Sprintf("https://staged.test/%03d", n), Origin: "https://source.test/", Depth: 2, Hops: 3}
	}
	require.NoError(t, s.StageDiscovery(ctx, "delivery", requests))
	page, e := s.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, e)
	require.Len(t, page.Entries, 128)
	require.False(t, page.Done)
	// Reading alone never transfers ownership.
	counts, e := s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 260, counts["deferred_discoveries"])
	corrupt := page
	corrupt.Entries = append([]StagedMigrationEntry(nil), page.Entries...)
	corrupt.Entries[100].SHA256 = fmt.Sprintf("%064d", 0)
	require.Error(t, s.AckStagedMigrationPage(ctx, corrupt))
	counts, e = s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 260, counts["deferred_discoveries"])
	require.NoError(t, s.AckStagedMigrationPage(ctx, page))
	require.NoError(t, s.AckStagedMigrationPage(ctx, page))
	require.NoError(t, s.Close())
	s, e = OpenStore(StoreParams{Path: root})
	require.NoError(t, e)
	defer s.Close()
	// A replay of the old source analysis must not recreate acknowledged rows.
	require.NoError(t, s.StageDiscovery(ctx, "delivery", requests))
	counts, e = s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 132, counts["deferred_discoveries"])
	cursor := page.Cursor
	total := 128
	for {
		page, e = s.ReadStagedMigrationPage(ctx, cursor, 128)
		require.NoError(t, e)
		for _, entry := range page.Entries {
			require.Equal(t, 2, entry.Request.Depth)
			require.Equal(t, 3, entry.Request.Hops)
		}
		if len(page.Entries) > 0 {
			require.NoError(t, s.AckStagedMigrationPage(ctx, page))
			total += len(page.Entries)
		}
		cursor = page.Cursor
		if page.Done {
			break
		}
	}
	require.Equal(t, 260, total)
	counts, e = s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["deferred_discoveries"])
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var saved string
		require.NoError(t, read(tx, "migration/origin-first/staging_cursor", &saved))
		require.Equal(t, cursor, saved)
		return nil
	}))
}

func TestStagedMigrationAcknowledgesRepeatedRoutingAndConcurrentPurge(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s, e := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	require.NoError(t, e)
	defer s.Close()
	requests := []message.FetcherRequest{{URI: "https://blocked.test/", Origin: "https://source.test/"}, {URI: "https://unrelated.test/", Origin: "https://source.test/"}}
	require.NoError(t, s.StageDiscovery(ctx, "routed-delivery", requests))
	page, e := s.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, e)
	require.Len(t, page.Entries, 2)
	// Cleanup may delete an entry after the destination commits and before ack.
	require.NoError(t, s.PurgeMatching(ctx, func(uri string) bool { return strings.Contains(uri, "blocked.test") }))
	require.NoError(t, s.AckStagedMigrationPage(ctx, page))
	require.NoError(t, s.AckStagedMigrationPage(ctx, page))
	counts, e := s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["deferred_discoveries"])
	require.NoError(t, s.VerifyNoMatches(ctx, func(uri string) bool { return strings.Contains(uri, "blocked.test") }))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var count int
		require.NoError(t, read(tx, fmt.Sprintf("discovery/%x/%08d", sha256.Sum256([]byte("routed-delivery")), 0), &count))
		require.Zero(t, count)
		return nil
	}))
}
