package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestCrawlLengthPreservesRetriesPurgeAndRestart(t *testing.T) {
	ctx := context.Background()
	p, err := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	params := CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "length", MaxAttempts: 3, NotifyDispatch: true}
	q, err := NewCrawlQueue(params)
	require.NoError(t, err)
	native := q.(*crawlQueue)
	defer native.Close()
	native.SetProtection(p)
	for i := 0; i < 3; i++ {
		body, err := json.Marshal(message.FetcherRequest{URI: fmt.Sprintf("https://host%d.test/page", i)})
		require.NoError(t, err)
		require.NoError(t, q.Put(types.Message{ID: fmt.Sprint(i), MessageType: types.FetcherRequestType, Message: body}, 0))
	}
	require.EqualValues(t, 3, q.Len(), "legacy path before index preparation")
	require.NoError(t, q.Start())
	first, retry, blocked := receiveCrawl(t, q), receiveCrawl(t, q), receiveCrawl(t, q)
	require.EqualValues(t, 3, q.Len(), "leases still occupy queue capacity")
	require.NoError(t, q.EndTransaction(first, true))
	require.EqualValues(t, 2, q.Len())
	require.NoError(t, q.EndTransaction(retry, false))
	require.EqualValues(t, 2, q.Len(), "retry preserves one logical pending request")
	var request message.FetcherRequest
	require.NoError(t, json.Unmarshal(blocked.Message, &request))
	_, err = p.Trigger(request.URI, "synthetic", "length", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	match := func(uri string) bool { return uri == request.URI }
	require.NoError(t, native.PurgeMatching(ctx, match))
	require.NoError(t, q.EndTransaction(blocked, true), "late blocked acknowledgment cannot recreate a row")
	require.EqualValues(t, 1, q.Len())
	require.NoError(t, native.Close())
	q, err = NewCrawlQueue(params)
	require.NoError(t, err)
	reopened := q.(*crawlQueue)
	defer reopened.Close()
	reopened.SetProtection(p)
	require.EqualValues(t, 1, q.Len())
	require.NoError(t, q.Start())
	delivered := receiveCrawl(t, q)
	require.Equal(t, retry.ID, delivered.ID)
	require.NoError(t, q.EndTransaction(delivered, true))
	require.Zero(t, q.Len())
	counts, err := reopened.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["completed"])
	require.Zero(t, counts["pending"]+counts["leased"]+counts["failed"])
}
