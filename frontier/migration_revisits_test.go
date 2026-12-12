package frontier

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestRevisitMigrationOwnsFutureRequestsWithoutPrimaryRecords(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir(), RevisitAfter: Lifetime(time.Hour)}
	s, err := OpenStore(params)
	require.NoError(t, err)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	due := time.Now().Add(24 * time.Hour).UnixNano()
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for n := 0; n < 260; n++ {
			entry := revisitEntry{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://page.test/%03d", n), Origin: "http://blocked.test/source", ScopeRoot: "http://page.test/", Depth: 4, Hops: 2, Attempt: 2, RequestID: "original"}, Origins: []int64{7, 13}}
			if e := write(tx, revisitKey(due, entry.URI), entry); e != nil {
				return e
			}
		}
		return write(tx, revisitKey(due, "http://blocked.test/"), revisitEntry{FetcherRequest: message.FetcherRequest{URI: "http://blocked.test/"}})
	}))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	source.SetProtection(p)
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	seen := map[string]bool{}
	cursor := ""
	scanned, blocked := 0, 0
	for {
		page, e := source.ReadRevisitMigrationPage(ctx, cursor, 128)
		require.NoError(t, e)
		require.LessOrEqual(t, page.Scanned, 128)
		scanned += page.Scanned
		blocked += page.Blocked
		for _, row := range page.Records {
			require.False(t, seen[row.Request.URI])
			seen[row.Request.URI] = true
			require.Equal(t, due, row.Due)
			require.Equal(t, 4, row.Request.Depth)
			require.Equal(t, 2, row.Request.Hops)
			require.Equal(t, 2, row.Request.Attempt)
			require.Equal(t, "original", string(row.Request.RequestID))
			require.Equal(t, []int64{7, 13}, row.Origins)
			require.Empty(t, row.Request.Origin)
			require.True(t, row.NormalPinned)
		}
		if page.Done {
			break
		}
		require.NotEqual(t, cursor, page.Cursor)
		cursor = page.Cursor
		key, e := hex.DecodeString(cursor)
		require.NoError(t, e)
		require.NoError(t, source.store.update(func(tx *badger.Txn) error { return tx.Delete(key) }))
	}
	require.Equal(t, 261, scanned)
	require.Equal(t, 1, blocked)
	require.Len(t, seen, 260)
	for _, limit := range []int{0, 129} {
		_, e := source.ReadRevisitMigrationPage(ctx, "", limit)
		require.Error(t, e)
	}
	_, err = source.ReadRevisitMigrationPage(ctx, "not-a-cursor", 128)
	require.Error(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = source.ReadRevisitMigrationPage(canceled, "", 128)
	require.ErrorIs(t, err, context.Canceled)
}
