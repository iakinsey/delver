package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
)

func TestQueuePublicationBatchReplayRestartAndCompletion(t *testing.T) {
	p := CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "batch", MaxAttempts: 3}
	q, e := NewCrawlQueue(p)
	require.NoError(t, e)
	s := q.(*crawlQueue)
	rows := []types.Message{}
	for i := 0; i < 8; i++ {
		rows = append(rows, crawlRequest(t, fmt.Sprintf("http://host-%d.test/", i)))
	}
	out, e := s.PutBatchContext(context.Background(), rows, 0)
	require.NoError(t, e)
	require.Len(t, out, 8)
	for _, r := range out {
		require.True(t, r.Committed)
		require.False(t, r.Suppressed)
	}
	_, e = s.PutBatchContext(context.Background(), rows, 0)
	require.NoError(t, e)
	require.EqualValues(t, 8, q.Len())
	require.NoError(t, s.Close())
	q, e = NewCrawlQueue(p)
	require.NoError(t, e)
	s = q.(*crawlQueue)
	defer s.Close()
	require.NoError(t, s.Start())
	for range rows {
		m := receiveCrawl(t, q)
		require.NoError(t, q.EndTransaction(m, true))
	}
	_, e = s.PutBatchContext(context.Background(), rows, 0)
	require.NoError(t, e)
	require.Zero(t, q.Len())
}
func TestQueuePublicationBatchSplitsAndSuppresses(t *testing.T) {
	q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "split", MaxAttempts: 3})
	require.NoError(t, e)
	s := q.(*crawlQueue)
	defer s.Close()
	require.NoError(t, s.db.Close())
	s.db, e = badger.Open(badger.DefaultOptions(s.params.Path).WithLogger(nil).WithSyncWrites(true).WithMemTableSize(1 << 20).WithValueThreshold(1024).WithBlockCacheSize(8 << 20))
	require.NoError(t, e)
	rows := []types.Message{}
	for i := 0; i < 128; i++ {
		m, e := s.normalizeMessage(crawlRequest(t, fmt.Sprintf("http://h-%03d.test/%s", i, strings.Repeat("a", 1800))))
		require.NoError(t, e)
		rows = append(rows, m)
	}
	e = s.db.Update(func(tx *badger.Txn) error {
		for _, m := range rows {
			if e := s.putRecord(tx, m); e != nil {
				return e
			}
		}
		return nil
	})
	require.ErrorIs(t, e, badger.ErrTxnTooBig)
	p, e := protection.Open(filepath.Join(t.TempDir(), "p.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	s.SetProtection(p)
	_, e = p.Trigger("http://h-001.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	out, e := s.PutBatchContext(context.Background(), rows, 0)
	require.NoError(t, e)
	require.Len(t, out, 128)
	require.True(t, out[1].Suppressed)
	require.False(t, out[1].Committed)
	require.EqualValues(t, 127, q.Len())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, e = s.PutBatchContext(ctx, rows, 0)
	require.ErrorIs(t, e, context.Canceled)
	require.Empty(t, out)
}

func TestQueuePublicationBatchCommitsPrefixBeforeLeasedGenerationConflict(t *testing.T) {
	q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "generation", MaxAttempts: 3, AcceptFrontierGenerations: true})
	require.NoError(t, e)
	s := q.(*crawlQueue)
	defer s.Close()
	old := crawlRequest(t, "http://busy.test/page")
	var request message.FetcherRequest
	require.NoError(t, json.Unmarshal(old.Message, &request))
	request.FrontierGeneration = "old"
	old.Message, e = json.Marshal(request)
	require.NoError(t, e)
	require.NoError(t, q.Put(old, 0))
	require.NoError(t, q.Start())
	leased := receiveCrawl(t, q)
	s.PauseDispatch(true)
	request.FrontierGeneration = "new"
	request.RequestID = types.NewV4()
	next := old
	next.ID = string(request.RequestID)
	next.Message, e = json.Marshal(request)
	require.NoError(t, e)
	other := crawlRequest(t, "http://ready.test/page")
	rows := []types.Message{other, next}
	out, e := s.PutBatchContext(context.Background(), rows, 0)
	require.Error(t, e)
	require.Contains(t, e.Error(), "still leased")
	require.Len(t, out, 1)
	require.True(t, out[0].Committed)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 1, counts["pending"])
	require.EqualValues(t, 1, counts["leased"])
	require.NoError(t, q.EndTransaction(leased, true))
	out, e = s.PutBatchContext(context.Background(), rows, 0)
	require.NoError(t, e)
	require.Len(t, out, 2)
	s.PauseDispatch(false)
	seen := map[string]bool{}
	for range 2 {
		m := receiveCrawl(t, q)
		require.False(t, seen[m.ID])
		seen[m.ID] = true
		require.NoError(t, q.EndTransaction(m, true))
	}
	require.Zero(t, q.Len())
}

func TestPublicationBatchCannotConfirmDifferentPendingGeneration(t *testing.T) {
	q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "pending-generation", MaxAttempts: 3, AcceptFrontierGenerations: true})
	require.NoError(t, e)
	s := q.(*crawlQueue)
	defer s.Close()
	old := crawlRequest(t, "http://pending.test/")
	var req message.FetcherRequest
	require.NoError(t, json.Unmarshal(old.Message, &req))
	req.FrontierGeneration = "old"
	old.Message, e = json.Marshal(req)
	require.NoError(t, e)
	require.NoError(t, q.Put(old, 0))
	req.FrontierGeneration = "new"
	req.RequestID = types.NewV4()
	next := old
	next.ID = string(req.RequestID)
	next.Message, e = json.Marshal(req)
	require.NoError(t, e)
	out, e := s.PutBatchContext(context.Background(), []types.Message{crawlRequest(t, "http://other.test/"), next}, 0)
	require.Error(t, e, "a different pending generation cannot confirm this requested identity")
	require.Len(t, out, 1)
	require.True(t, out[0].Committed)
	require.EqualValues(t, 2, q.Len())
	require.NoError(t, q.Start())
	for range 2 {
		oldDelivery := receiveCrawl(t, q)
		require.NoError(t, q.EndTransaction(oldDelivery, true))
	}
	out, e = s.PutBatchContext(context.Background(), []types.Message{next}, 0)
	require.NoError(t, e)
	require.Len(t, out, 1)
	delivered := receiveCrawl(t, q)
	require.NoError(t, json.Unmarshal(delivered.Message, &req))
	require.EqualValues(t, "new", req.FrontierGeneration)
	require.NoError(t, q.EndTransaction(delivered, true))
}
