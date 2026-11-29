package queue

import (
	"context"
	"encoding/json"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestBlockedFileDeliveryCannotResurrectAfterPurge(t *testing.T) {
	ctx := context.Background()
	p, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	root := t.TempDir()
	q := NewFileQueue(FileQueueParams{Path: filepath.Join(root, "queue"), DlqPath: filepath.Join(root, "failed"), Name: "fixture", MaxAttempts: 3}).(*fileQueue)
	require.NoError(t, q.Prepare())
	q.SetProtection(p)
	m, e := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://blocked.test/"}, StoreKey: types.UUID("synthetic-object")}, types.FetcherResponseType)
	require.NoError(t, e)
	require.NoError(t, q.Put(m, 0))
	leased, e := q.next()
	require.NoError(t, e)
	require.NotNil(t, leased)
	_, e = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	var objects []string
	ctx = protection.WithCleanupObjects(ctx, func(keys []string) error { objects = append(objects, keys...); return nil })
	require.NoError(t, q.PurgeMatching(ctx, match))
	require.Contains(t, objects, "synthetic-object")
	leased.LastError = "late failure"
	require.NoError(t, q.EndTransaction(*leased, false))
	require.NoError(t, q.VerifyNoMatches(ctx, match))
	require.Zero(t, q.Len())
	entries, e := os.ReadDir(q.dlqPath)
	require.NoError(t, e)
	require.Empty(t, entries)
	raw, _ := json.Marshal(leased)
	require.NoError(t, verifyPayload([]byte(`{"uri":"http://good.test/"}`), match))
	require.NotEmpty(t, raw)
}
