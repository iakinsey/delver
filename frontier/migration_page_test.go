package frontier

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestPrimaryMigrationPageBudgetDeletedCursorAndProtection(t *testing.T) {
	ctx := context.Background()
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	p, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	s.SetProtection(p)
	for n := 0; n < 260; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://page.test/%03d", n), Origin: "http://blocked.test/source", ScopeRoot: "http://page.test/", Depth: 2, Hops: 3}))
	}
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://blocked.test/"}))
	_, e = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	seen := map[uint64]bool{}
	cursor := ""
	scanned := 0
	blocked := 0
	for {
		page, e := s.ReadPrimaryMigrationPage(ctx, cursor, 128)
		require.NoError(t, e)
		require.LessOrEqual(t, page.Scanned, 128)
		require.NotEqual(t, cursor, page.Cursor)
		for _, row := range page.Records {
			require.False(t, seen[row.ID])
			seen[row.ID] = true
			require.Empty(t, row.Candidate.Request.Origin)
			require.Equal(t, 2, row.Candidate.Request.Depth)
			require.Equal(t, 3, row.Candidate.Request.Hops)
		}
		scanned += page.Scanned
		blocked += page.Blocked
		cursor = page.Cursor
		if page.Done {
			break
		}
		// Resume seeks strictly after the encoded key even if cleanup deleted it.
		key, e := hex.DecodeString(cursor)
		require.NoError(t, e)
		require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return tx.Delete(key) }))
	}
	require.Equal(t, 261, scanned)
	require.Equal(t, 1, blocked)
	require.Len(t, seen, 260)
	_, e = s.ReadPrimaryMigrationPage(ctx, "broken", 128)
	require.Error(t, e)
	_, e = s.ReadPrimaryMigrationPage(ctx, "", 129)
	require.Error(t, e)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, e = s.ReadPrimaryMigrationPage(cancelled, "", 128)
	require.ErrorIs(t, e, context.Canceled)
}

func TestPrimaryMigrationPageReadsNumericAuthorityWithoutLegacyIndexes(t *testing.T) {
	ctx := context.Background()
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	for n := 0; n < 3; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://numeric.test/%d", n)}))
	}
	activateOriginFixture(t, s)
	compactOriginFixture(t, s, 128)
	page, e := s.ReadPrimaryMigrationPage(ctx, "", 2)
	require.NoError(t, e)
	require.Len(t, page.Records, 2)
	require.False(t, page.Done)
	key, e := hex.DecodeString(page.Cursor)
	require.NoError(t, e)
	require.Contains(t, string(key), "mc/url/")
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return tx.Delete(key) }))
	rest, e := s.ReadPrimaryMigrationPage(ctx, page.Cursor, 128)
	require.NoError(t, e)
	require.Len(t, rest.Records, 1)
	require.True(t, rest.Done)
	require.Greater(t, rest.Records[0].ID, page.Records[1].ID)
}
