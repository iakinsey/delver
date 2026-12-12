package queue

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func residentDeliveryQueue(t *testing.T, path string) *crawlQueue {
	t.Helper()
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 4
	p.Maximum = 4
	c, err := flow.New(flow.WithBroker(context.Background(), flow.NewBroker(flow.ExecutionLimits{Concurrency: 4, HostConcurrency: 2})), t.Name(), p, nil)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	base, err := NewResidentDeliveryCrawlQueue(CrawlQueueParams{Path: path, CrawlID: "resident", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, err)
	q := base.(*crawlQueue)
	q.SetOriginAdmission(c, 2, 16, 32)
	q.SetDispatchGate(c.Acquire)
	t.Cleanup(func() { require.NoError(t, q.Close()) })
	return q
}

func TestResidentDeliveryDoesNotWriteClaimAndRecoversUnfinishedWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q")
	q := residentDeliveryQueue(t, path)
	m := crawlRequest(t, "http://fixture.test/page")
	require.NoError(t, q.Put(m, 0))
	before := q.commits.Load()
	require.NoError(t, q.Start())
	delivery := receiveCrawl(t, q)
	require.Equal(t, before, q.commits.Load(), "delivery must not need another synchronous write")
	counts, err := q.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 0, counts["pending"])
	require.EqualValues(t, 1, counts["leased"])
	key, err := q.key(delivery)
	require.NoError(t, err)
	require.NoError(t, q.db.View(func(tx *badger.Txn) error {
		item, err := tx.Get(key)
		if err != nil {
			return err
		}
		var record crawlRecord
		if err = item.Value(func(raw []byte) error { return json.Unmarshal(raw, &record) }); err != nil {
			return err
		}
		require.Equal(t, "pending", record.State, "durable unfinished record must remain until acknowledgment")
		return nil
	}))
	select {
	case duplicate := <-q.GetChannel():
		t.Fatal("duplicate ownership", duplicate.ID)
	case <-time.After(60 * time.Millisecond):
	}
	require.NoError(t, q.Close()) // No completion; reopening must recover it.
	reopened := residentDeliveryQueue(t, path)
	require.NoError(t, reopened.Start())
	again := receiveCrawl(t, reopened)
	require.Equal(t, delivery.ID, again.ID)
	require.NoError(t, reopened.EndTransaction(again, true))
	require.NoError(t, reopened.Close())
	third := residentDeliveryQueue(t, path)
	require.NoError(t, third.Start())
	select {
	case duplicate := <-third.GetChannel():
		t.Fatal("committed completion replayed", duplicate.ID)
	case <-time.After(60 * time.Millisecond):
	}
}

func TestResidentDeliveryBetterPathKeepsSavedOutputsUntilAcknowledgment(t *testing.T) {
	q := residentDeliveryQueue(t, filepath.Join(t.TempDir(), "q"))
	m := crawlRequest(t, "http://fixture.test/page")
	var request message.FetcherRequest
	require.NoError(t, json.Unmarshal(m.Message, &request))
	request.Depth = 5
	m.Message, _ = json.Marshal(request)
	require.NoError(t, q.Put(m, 0))
	require.NoError(t, q.Start())
	delivery := receiveCrawl(t, q)
	out := types.Message{ID: "stable-output", MessageType: types.FetcherRequestType, Message: json.RawMessage(`{"uri":"http://fixture.test/out"}`)}
	require.NoError(t, q.SaveOutputs(delivery, []types.Message{out}))
	request.Depth = 1
	better := m
	better.Message, _ = json.Marshal(request)
	require.NoError(t, q.Put(better, 0))
	outputs, found, err := q.LoadOutputs(delivery)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, outputs, 1)
	require.Equal(t, out.ID, outputs[0].ID)
	require.NoError(t, q.EndTransaction(delivery, true))
	next := receiveCrawl(t, q)
	require.NoError(t, json.Unmarshal(next.Message, &request))
	require.Equal(t, 1, request.Depth)
	require.NoError(t, q.EndTransaction(next, true))
}

func TestResidentDeliveryPausePurgeAndLateAcknowledgment(t *testing.T) {
	q := residentDeliveryQueue(t, filepath.Join(t.TempDir(), "q"))
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	q.SetProtection(policy)
	q.PauseDispatch(true)
	require.NoError(t, q.Put(crawlRequest(t, "http://blocked.test/page"), 0))
	require.NoError(t, q.Start())
	select {
	case <-q.GetChannel():
		t.Fatal("paused delivery escaped")
	case <-time.After(40 * time.Millisecond):
	}
	q.PauseDispatch(false)
	delivery := receiveCrawl(t, q)
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, q.PurgeMatching(context.Background(), match))
	require.NoError(t, q.EndTransaction(delivery, false))
	require.NoError(t, q.VerifyNoMatches(context.Background(), match))
	require.Zero(t, q.origins.Metrics()["origin_outstanding"])
	require.Zero(t, q.observer.Load().Snapshot().Active)
}
