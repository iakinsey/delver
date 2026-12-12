package frontier

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestMigrationPrimaryReadsAuthoritativeRowsAndSeeksDeletedCursor(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "source")})
	require.NoError(t, err)
	defer s.Close()
	for _, uri := range []string{"http://a.test/", "http://b.test/", "http://c.test/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 3, Hops: 2}))
	}
	first, err := s.MigrationPrimary(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, first.Records, 1)
	require.False(t, first.Done)
	require.Equal(t, 3, first.Records[0].Request.Depth)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Delete([]byte(first.Cursor)) }))
	// Scheduling indexes are intentionally stale; migration must not trust them.
	next, err := s.MigrationPrimary(ctx, first.Cursor, 1)
	require.NoError(t, err)
	require.Len(t, next.Records, 1)
	require.Equal(t, "http://b.test/", next.Records[0].Request.URI)
	final, err := s.MigrationPrimary(ctx, next.Cursor, 128)
	require.NoError(t, err)
	require.True(t, final.Done)
	require.Len(t, final.Records, 1)
	require.Equal(t, "http://c.test/", final.Records[0].Request.URI)
	end, err := s.MigrationPrimary(ctx, final.Cursor, 128)
	require.NoError(t, err)
	require.True(t, end.Done)
	require.Equal(t, final.Cursor, end.Cursor)
	require.Empty(t, end.Records)
	_, err = s.MigrationPrimary(ctx, "", 129)
	require.Error(t, err)
}
func TestMigrationPrimaryDoesNotConfuseGenerationOrIgnoreCancellation(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "source")})
	require.NoError(t, err)
	_, err = s.MigrationPrimary(context.Background(), "id:1234", 128)
	require.Error(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.MigrationPrimary(ctx, "", 128)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, s.Close())
	_, err = s.MigrationPrimary(context.Background(), "", 128)
	require.Error(t, err)
}

func TestMigrationStagedKeepsBoundedPagesAndDeletedCursor(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "source")})
	require.NoError(t, err)
	defer s.Close()
	requests := make([]message.FetcherRequest, 257)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://fixture.test/%03d", i), Depth: i % 8, Hops: 2}
	}
	require.NoError(t, s.StageDiscovery(ctx, "delivery", requests))
	first, err := s.MigrationStaged(ctx, "", 128, false)
	require.NoError(t, err)
	require.Len(t, first.Requests, 128)
	require.False(t, first.Done)
	require.NoError(t, s.PurgeMatching(ctx, func(raw string) bool { return raw == first.Requests[127].URI }))
	next, err := s.MigrationStaged(ctx, first.Cursor, 128, false)
	require.NoError(t, err)
	require.Len(t, next.Requests, 128)
	require.Equal(t, requests[128].URI, next.Requests[0].URI)
	last, err := s.MigrationStaged(ctx, next.Cursor, 128, false)
	require.NoError(t, err)
	require.True(t, last.Done)
	require.Len(t, last.Requests, 1)
	require.Equal(t, requests[256].URI, last.Requests[0].URI)
}
func TestMigrationStagedRemovesBlockedProvenanceWithoutDroppingAllowedDestination(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "source")})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: "http://allowed.test/", Origin: "http://blocked.test/source", ScopeRoot: "http://blocked.test/"}, {URI: "http://blocked.test/page"}}))
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	s.SetProtection(policy)
	page, err := s.MigrationStaged(ctx, "", 128, false)
	require.NoError(t, err)
	require.True(t, page.Done)
	require.Equal(t, 2, page.Scanned)
	require.Equal(t, 1, page.Blocked)
	require.Len(t, page.Requests, 1)
	require.Equal(t, "http://allowed.test/", page.Requests[0].URI)
	require.Empty(t, page.Requests[0].Origin)
	require.Empty(t, page.Requests[0].ScopeRoot)
}
