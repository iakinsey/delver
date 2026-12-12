package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOriginQueueSkipsLegacyBusyPrefixesAndRebuilds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q")
	q, err := NewCrawlQueue(CrawlQueueParams{Path: path, CrawlID: "legacy", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, err)
	for i := 0; i < 20; i++ {
		require.NoError(t, q.Put(crawlRequest(t, fmt.Sprintf("http://a.test/%02d", i)), 0))
	}
	require.NoError(t, q.(interface{ Close() error }).Close())
	broker := flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	p := flow.Default()
	p.Concurrency = 8
	p.Maximum = 8
	p.Mode = "fixed"
	c, err := flow.New(flow.WithBroker(context.Background(), broker), t.Name(), p, nil)
	require.NoError(t, err)
	defer c.Close()
	q, err = NewCrawlQueue(CrawlQueueParams{Path: path, CrawlID: "legacy", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, err)
	native := q.(*crawlQueue)
	native.SetOriginAdmission(c, 16, 4, 24)
	native.SetDispatchGate(c.Acquire)
	require.NoError(t, q.Start())
	defer native.Close()
	get := func() types.Message {
		select {
		case m := <-q.GetChannel():
			return m
		case <-time.After(2 * time.Second):
			t.Fatal("queue made no progress")
			return types.Message{}
		}
	}
	one, two := get(), get()
	select {
	case <-q.GetChannel():
		t.Fatal("third hot request leased")
	case <-time.After(40 * time.Millisecond):
	}
	cold := crawlRequest(t, "http://z.test/")
	require.NoError(t, q.Put(cold, 0))
	third := get()
	var req message.FetcherRequest
	require.NoError(t, json.Unmarshal(third.Message, &req))
	require.True(t, strings.Contains(req.URI, "z.test"))
	used, raw, err := native.PublicationState()
	require.NoError(t, err)
	require.EqualValues(t, 3, used)
	require.EqualValues(t, 21, raw)
	require.NoError(t, q.EndTransaction(third, true))
	require.NoError(t, q.EndTransaction(one, true))
	next := get()
	require.NoError(t, q.EndTransaction(next, true))
	require.NoError(t, q.EndTransaction(two, true))
	require.NoError(t, native.Close())
	require.Zero(t, c.Snapshot().Active)
	require.Zero(t, native.origins.Metrics()["origin_outstanding"])
}
func TestOriginQueueRollbackPauseAndLatePurgeAcknowledgment(t *testing.T) {
	q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "purge", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, e)
	native := q.(*crawlQueue)
	b := flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	p := flow.Default()
	p.Concurrency = 8
	p.Maximum = 8
	p.Mode = "fixed"
	c, e := flow.New(flow.WithBroker(context.Background(), b), t.Name(), p, nil)
	require.NoError(t, e)
	defer c.Close()
	native.SetOriginAdmission(c, 16, 4, 24)
	native.SetDispatchGate(c.Acquire)
	policy, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	native.SetProtection(policy)
	require.NoError(t, native.Start())
	defer native.Close()
	m := crawlRequest(t, "http://blocked.test/a")
	var request message.FetcherRequest
	require.NoError(t, json.Unmarshal(m.Message, &request))
	cancel, ok, e := native.TryPublication(request)
	require.NoError(t, e)
	require.True(t, ok)
	native.PauseDispatch(true)
	require.NoError(t, native.Put(m, 0))
	cancel()
	time.Sleep(30 * time.Millisecond)
	require.Zero(t, c.Snapshot().Active)
	select {
	case <-native.GetChannel():
		t.Fatal("paused delivery leased")
	default:
	}
	other := crawlRequest(t, "http://other.test/b")
	key, e := native.key(other)
	require.NoError(t, e)
	data, e := json.Marshal(crawlRecord{Message: other, State: "pending"})
	require.NoError(t, e)
	failure := errors.New("injected rollback")
	require.ErrorIs(t, native.update(context.Background(), func(tx *badger.Txn) error {
		if e := native.setRecord(tx, key, data); e != nil {
			return e
		}
		return failure
	}), failure)
	require.EqualValues(t, 1, native.origins.Metrics()["origin_outstanding"])
	native.PauseDispatch(false)
	leased := receiveCrawl(t, native)
	_, e = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, native.PurgeMatching(context.Background(), match))
	require.Zero(t, native.origins.Metrics()["origin_outstanding"])
	require.NoError(t, native.EndTransaction(leased, false))
	require.NoError(t, native.VerifyNoMatches(context.Background(), match))
	require.Zero(t, c.Snapshot().Active)
	require.NoError(t, native.Close())
}

func TestOriginQueuesShareCapacityAcrossCrawlsAndLoweredLimits(t *testing.T) {
	b := flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 8
	p.Maximum = 8
	queues := []*crawlQueue{}
	controllers := []*flow.Controller{}
	for i := 0; i < 2; i++ {
		c, e := flow.New(flow.WithBroker(context.Background(), b), fmt.Sprint(i), p, nil)
		require.NoError(t, e)
		controllers = append(controllers, c)
		defer c.Close()
		q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: fmt.Sprint(i), MaxAttempts: 3, NotifyDispatch: true})
		require.NoError(t, e)
		native := q.(*crawlQueue)
		queues = append(queues, native)
		native.SetOriginAdmission(c, 16, 4, 32)
		native.SetDispatchGate(c.Acquire)
		for j := 0; j < 8; j++ {
			require.NoError(t, q.Put(crawlRequest(t, fmt.Sprintf("http://shared.test/%d", j)), 0))
		}
		require.NoError(t, q.Start())
		defer native.Close()
	}
	// Either queue may win the first two shared slots; both must drain without
	// cancellation, lost records, duplicate leases, or leaked process permits.
	completed := []int{0, 0}
	deadline := time.After(5 * time.Second)
	lowered := false
	for completed[0]+completed[1] < 16 {
		var m types.Message
		at := -1
		select {
		case m = <-queues[0].GetChannel():
			at = 0
		case m = <-queues[1].GetChannel():
			at = 1
		case <-deadline:
			t.Fatal("shared-origin queues stalled")
		}
		total := int64(0)
		for _, q := range queues {
			total += q.origins.Metrics()["origin_executing"]
		}
		require.LessOrEqual(t, total, int64(2))
		if !lowered {
			require.NoError(t, b.SetLimits(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 1}))
			lowered = true
		}
		require.NoError(t, queues[at].EndTransaction(m, true))
		completed[at]++
	}
	require.Equal(t, []int{8, 8}, completed)
	for i, q := range queues {
		require.NoError(t, q.Close())
		require.Zero(t, controllers[i].Snapshot().Active)
		require.Zero(t, q.origins.Metrics()["origin_outstanding"])
	}
}

func TestPausedNativeQueueRetainsBacklogWithoutBlockingOtherCrawl(t *testing.T) {
	b := flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 8
	p.Maximum = 8
	c, e := flow.New(flow.WithBroker(context.Background(), b), "paused-native", p, nil)
	require.NoError(t, e)
	defer c.Close()
	second, e := flow.New(flow.WithBroker(context.Background(), b), "active-native", p, nil)
	require.NoError(t, e)
	defer second.Close()
	q, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "paused"), CrawlID: "paused", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, e)
	native := q.(*crawlQueue)
	defer native.Close()
	native.PauseDispatch(true)
	native.SetOriginAdmission(c, 16, 4, 16)
	native.SetDispatchGate(c.Acquire)
	for i := 0; i < 2; i++ {
		require.NoError(t, q.Put(crawlRequest(t, fmt.Sprintf("http://same.test/%d", i)), 0))
	}
	require.NoError(t, q.Start())
	other, e := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "active"), CrawlID: "active", MaxAttempts: 3, NotifyDispatch: true})
	require.NoError(t, e)
	active := other.(*crawlQueue)
	defer active.Close()
	active.SetOriginAdmission(second, 16, 4, 16)
	active.SetDispatchGate(second.Acquire)
	m := crawlRequest(t, "http://same.test/other")
	var req message.FetcherRequest
	require.NoError(t, json.Unmarshal(m.Message, &req))
	release, ok, e := active.TryPublication(req)
	require.NoError(t, e)
	require.True(t, ok)
	require.NoError(t, other.Put(m, 0))
	release()
	require.NoError(t, other.Start())
	delivered := receiveCrawl(t, other)
	require.NoError(t, other.EndTransaction(delivered, true))
	require.Zero(t, c.Snapshot().Active)
	require.EqualValues(t, 2, q.Len())
	native.PauseDispatch(false)
	for range 2 {
		m := receiveCrawl(t, q)
		require.NoError(t, q.EndTransaction(m, true))
	}
	require.Zero(t, q.Len())
	require.Zero(t, c.Snapshot().Active)
}

func TestOriginEmptyPollingRetainsCursorAndFindsNextArrival(t *testing.T) {
	q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "empty", MaxAttempts: 3})
	require.NoError(t, err)
	s := q.(*crawlQueue)
	defer s.Close()
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 4
	p.Maximum = 4
	c, err := flow.New(context.Background(), t.Name(), p, nil)
	require.NoError(t, err)
	defer c.Close()
	s.SetOriginAdmission(c, 2, 16, 64)
	first := crawlRequest(t, "http://first.test/")
	require.NoError(t, q.Put(first, 0))
	require.NoError(t, s.Prepare())
	_, m, release, err := s.originCandidate(context.Background())
	require.NoError(t, err)
	require.NotNil(t, m)
	require.NotNil(t, release)
	require.Equal(t, first.ID, m.ID)
	require.NoError(t, s.EndTransaction(*m, true))
	release()
	cursor := append([]byte(nil), s.originCursor...)
	require.NotEmpty(t, cursor)
	for i := 0; i < 5; i++ {
		_, m, release, err = s.originCandidate(context.Background())
		require.NoError(t, err)
		require.Nil(t, m)
		require.Nil(t, release)
		require.Equal(t, cursor, s.originCursor)
	}
	next := crawlRequest(t, "http://next.test/")
	require.NoError(t, q.Put(next, 0))
	_, m, release, err = s.originCandidate(context.Background())
	require.NoError(t, err)
	require.NotNil(t, m)
	require.NotNil(t, release)
	defer release()
	require.Equal(t, next.ID, m.ID)
}
