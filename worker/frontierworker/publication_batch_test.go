package frontierworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"github.com/stretchr/testify/require"
)

var errPublicationFault = errors.New("injected publication boundary failure")

type faultPublicationStore struct {
	*frontier.Store
	boundary string
	fired    bool
}

func (s *faultPublicationStore) ReserveBatch(ctx context.Context, rows []frontier.Candidate) ([]frontier.Candidate, error) {
	if s.boundary == "reserve" && !s.fired {
		s.fired = true
		r, e := s.Store.ReserveBatch(ctx, rows[:1])
		if e != nil {
			return r, e
		}
		return r, errPublicationFault
	}
	return s.Store.ReserveBatch(ctx, rows)
}
func (s *faultPublicationStore) PublishedBatch(ctx context.Context, rows []frontier.Candidate) (int, error) {
	if s.boundary == "ack" && !s.fired && len(rows) > 0 {
		s.fired = true
		n, e := s.Store.PublishedBatch(ctx, rows[:1])
		if e != nil {
			return n, e
		}
		return n, errPublicationFault
	}
	return s.Store.PublishedBatch(ctx, rows)
}

type faultPublicationQueue struct {
	queue.Queue
	boundary string
	fired    bool
}

func (q *faultPublicationQueue) PutBatchContext(ctx context.Context, rows []types.Message, p int) ([]queue.EnqueueResult, error) {
	target := q.Queue.(publicationBatchQueue)
	if q.boundary == "enqueue" && !q.fired && len(rows) > 0 {
		q.fired = true
		r, e := target.PutBatchContext(ctx, rows[:1], p)
		if e != nil {
			return r, e
		}
		return r, errPublicationFault
	}
	return target.PutBatchContext(ctx, rows, p)
}
func TestPublicationBatchRecoversEveryCommitBoundary(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		for _, boundary := range []string{"reserve", "enqueue", "ack"} {
			t.Run(strategy+"/"+boundary, func(t *testing.T) {
				ctx := context.Background()
				params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
				s, e := frontier.OpenStore(params)
				require.NoError(t, e)
				for i := 0; i < 16; i++ {
					require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%02d.test/", i)}))
				}
				qp := queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "boundaries", MaxAttempts: 3}
				q, e := queue.NewCrawlQueue(qp)
				require.NoError(t, e)
				wrapped := &faultPublicationStore{Store: s, boundary: boundary}
				output := &faultPublicationQueue{Queue: q, boundary: boundary}
				w, e := New(Params{Store: wrapped, Output: output, Strategy: strategy, LowWater: 32, BatchSize: 16, Window: 64}, "publisher")
				require.NoError(t, e)
				require.ErrorIs(t, w.publish(ctx), errPublicationFault)
				require.NoError(t, q.(interface{ Close() error }).Close())
				require.NoError(t, s.Close())
				s, e = frontier.OpenStore(params)
				require.NoError(t, e)
				defer s.Close()
				q, e = queue.NewCrawlQueue(qp)
				require.NoError(t, e)
				defer q.(interface{ Close() error }).Close()
				w, e = New(Params{Store: s, Output: q, Strategy: strategy, LowWater: 32, BatchSize: 16, Window: 64}, "publisher")
				require.NoError(t, e)
				require.NoError(t, w.publish(ctx))
				require.EqualValues(t, 16, q.Len())
				counts, e := s.Counts()
				require.NoError(t, e)
				require.Zero(t, counts["reserved"])
				require.NoError(t, q.Start())
				seen := map[string]bool{}
				for range 16 {
					m := <-q.GetChannel()
					require.False(t, seen[m.ID], "duplicate delivery")
					seen[m.ID] = true
					require.NoError(t, q.EndTransaction(m, true))
				}
				require.Len(t, seen, 16)
				require.Zero(t, q.Len())
			})
		}
	}
}

type orderedBatchStore struct {
	frontier.FrontierStore
	rejected  map[string]bool
	published []string
}

func (s *orderedBatchStore) RepeatedAdmissionShare() int { return 10 }
func (s *orderedBatchStore) ReserveBatch(_ context.Context, rows []frontier.Candidate) ([]frontier.Candidate, error) {
	out := []frontier.Candidate{}
	for _, c := range rows {
		if s.rejected[c.Request.URI] {
			return out, frontier.ErrCooling
		}
		out = append(out, c)
	}
	return out, nil
}
func (s *orderedBatchStore) PublishedBatch(_ context.Context, rows []frontier.Candidate) (int, error) {
	for _, c := range rows {
		s.published = append(s.published, c.Request.URI)
	}
	return len(rows), nil
}

type acceptingBatchQueue struct{ queue.Queue }

func (q acceptingBatchQueue) PutBatchContext(_ context.Context, rows []types.Message, _ int) ([]queue.EnqueueResult, error) {
	out := make([]queue.EnqueueResult, len(rows))
	for i := range out {
		out[i].Committed = true
	}
	return out, nil
}

func TestPublicationBatchPreservesTraversalAndPriorityTurns(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		for seed := 0; seed < 16; seed++ {
			t.Run(fmt.Sprintf("%s/%d", strategy, seed), func(t *testing.T) {
				storage := &orderedBatchStore{rejected: map[string]bool{}}
				output := acceptingBatchQueue{}
				w, e := New(Params{Store: storage, Output: output, Strategy: strategy, RetryShare: .2, BatchSize: 8, LowWater: 64, Window: 64}, "publisher")
				require.NoError(t, e)
				rows := make([]frontier.Candidate, 32)
				scores := map[string]float64{}
				for i := range rows {
					host := fmt.Sprintf("http://site-%d.test", (i+seed)%5)
					uri := fmt.Sprintf("%s/%d", host, i)
					rows[i] = frontier.Candidate{Request: message.FetcherRequest{URI: uri, Host: host, Depth: (i + seed) % 4, Attempt: (i + seed) % 3 / 2}, Sequence: int64(i + 1), Repeated: (i+seed)%4 == 0}
					scores[host] = float64((i + seed) % 7)
					if (i+seed)%7 == 0 {
						storage.rejected[uri] = true
					}
				}
				simulation, e := New(w.Params, "publisher")
				require.NoError(t, e)
				remaining := append([]frontier.Candidate{}, rows...)
				expected := []string{}
				for len(remaining) > 0 {
					at, e := simulation.selectCandidate(remaining, simulation.lastHost, simulation.step, simulation.repeatedStep, scores)
					require.NoError(t, e)
					c := remaining[at]
					remaining = append(remaining[:at], remaining[at+1:]...)
					if storage.rejected[c.Request.URI] {
						continue
					}
					expected = append(expected, c.Request.URI)
					simulation.step++
					if c.Request.Attempt == 0 {
						simulation.repeatedStep++
					}
					simulation.lastHost = util.SiteKey(c.Request.Host)
				}
				result, e := w.publishBatches(context.Background(), storage, output, rows, 64, scores)
				require.NoError(t, e)
				require.Equal(t, expected, storage.published)
				require.Equal(t, len(expected), result.published)
				require.Equal(t, simulation.step, w.step)
				require.Equal(t, simulation.repeatedStep, w.repeatedStep)
			})
		}
	}
}

type singlePublicationStore struct{ frontier.FrontierStore }
type singlePublicationQueue struct{ queue.Queue }

func TestPublicationCommitCountsAcrossAllThreeStages(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprint(batch), func(t *testing.T) {
			ctx := context.Background()
			policy := flow.Default()
			policy.Mode = "fixed"
			controller, e := flow.New(ctx, t.Name(), policy, nil)
			require.NoError(t, e)
			defer controller.Close()
			s, e := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
			require.NoError(t, e)
			defer s.Close()
			s.SetFlow(controller)
			for i := 0; i < 128; i++ {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%03d.test/", i)}))
			}
			q, e := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "commit-counts", MaxAttempts: 3})
			require.NoError(t, e)
			defer q.(interface{ Close() error }).Close()
			var storage frontier.FrontierStore = s
			var output queue.Queue = q
			if !batch {
				storage = singlePublicationStore{s}
				output = singlePublicationQueue{q}
			}
			w, e := New(Params{Store: storage, Output: output, Strategy: "breadth_first", LowWater: 128, BatchSize: 128, Window: 128}, "publisher")
			require.NoError(t, e)
			require.NoError(t, w.publish(ctx))
			require.EqualValues(t, 128, q.Len())
			expected := int64(128)
			if batch {
				expected = 1
			}
			counters := controller.Snapshot().Counters
			require.Equal(t, expected, counters["publication_reservation_commits"])
			require.Equal(t, expected, counters["publication_acknowledgment_commits"])
			queueCounters := q.(interface{ Performance() map[string]int64 }).Performance()
			require.Equal(t, expected, queueCounters["committed_transactions"])
		})
	}
}

func TestPublicationGenerationWaitDoesNotStallUnrelatedReadyWork(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprint(batch), func(t *testing.T) { testGenerationWaitProgress(t, batch) })
	}
}
func testGenerationWaitProgress(t *testing.T, batch bool) {
	ctx := context.Background()
	s, e := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, e)
	defer s.Close()
	uri := "http://blocked-generation.test/"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 0}))
	for i := 0; i < 15; i++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://ready-%d.test/", i), Depth: 1}))
	}
	rows, _, e := s.Pending(ctx, "", 32)
	require.NoError(t, e)
	var request message.FetcherRequest
	for _, c := range rows {
		if c.Request.URI == uri {
			request = c.Request
		}
	}
	old := request
	old.FrontierGeneration = types.NewV4()
	old.RequestID = types.NewV4()
	body, e := json.Marshal(old)
	require.NoError(t, e)
	q, e := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "generation-progress", MaxAttempts: 3, AcceptFrontierGenerations: true})
	require.NoError(t, e)
	defer q.(interface{ Close() error }).Close()
	require.NoError(t, q.Put(types.Message{ID: string(old.RequestID), MessageType: types.FetcherRequestType, Message: body}, 0))
	w, e := New(Params{Store: s, Output: q, Strategy: "breadth_first", LowWater: 32, BatchSize: 16, Window: 32}, "publisher")
	require.NoError(t, e)
	if !batch {
		w.Selector = frontier.Strategy("breadth_first")
	}
	require.NoError(t, w.publish(ctx))
	require.EqualValues(t, 15, w.step)
	require.EqualValues(t, 16, q.Len())
	counts, e := s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 1, counts["reserved"])
	require.NoError(t, q.Start())
	seen := map[string]bool{}
	for range 16 {
		m := <-q.GetChannel()
		var r message.FetcherRequest
		require.NoError(t, json.Unmarshal(m.Message, &r))
		require.False(t, seen[r.URI])
		seen[r.URI] = true
		require.NoError(t, q.EndTransaction(m, true))
		require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: r, Success: true, HTTPCode: 200}))
	}
	require.NoError(t, w.publish(ctx))
	require.EqualValues(t, 16, w.step)
	require.EqualValues(t, 1, q.Len())
	m := <-q.GetChannel()
	var next message.FetcherRequest
	require.NoError(t, json.Unmarshal(m.Message, &next))
	require.Equal(t, request.FrontierGeneration, next.FrontierGeneration)
	require.Equal(t, request.RequestID, next.RequestID)
	require.NoError(t, q.EndTransaction(m, true))
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: next, Success: true, HTTPCode: 200}))
	counts, e = s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["pending_and_active"])
}

type generationBusyQueue struct {
	queue.Queue
	busy string
}

func (q generationBusyQueue) PutBatchContext(_ context.Context, rows []types.Message, _ int) ([]queue.EnqueueResult, error) {
	out := []queue.EnqueueResult{}
	for i, m := range rows {
		var req message.FetcherRequest
		if e := json.Unmarshal(m.Message, &req); e != nil {
			return out, e
		}
		if req.URI == q.busy {
			return out, &queue.GenerationPendingError{Index: i, Err: errors.New("synthetic unfinished generation")}
		}
		out = append(out, queue.EnqueueResult{Committed: true})
	}
	return out, nil
}
func TestGenerationDeferralAndReservationRejectionRestoreExactOrder(t *testing.T) {
	for _, tc := range []struct {
		busy, cooling int
		want          []int
	}{{5, 3, []int{4, 2, 1, 0}}, {4, 1, []int{5, 3, 2, 0}}} {
		t.Run(fmt.Sprint(tc.busy), func(t *testing.T) {
			rows := make([]frontier.Candidate, 6)
			for i := range rows {
				rows[i] = frontier.Candidate{Request: message.FetcherRequest{URI: fmt.Sprintf("http://h-%d.test/", i), Host: fmt.Sprintf("http://h-%d.test", i), Depth: i}}
			}
			s := &orderedBatchStore{rejected: map[string]bool{rows[tc.cooling].Request.URI: true}}
			q := generationBusyQueue{busy: rows[tc.busy].Request.URI}
			w, e := New(Params{Store: s, Output: q, Strategy: "depth_first", LowWater: 8, BatchSize: 8, Window: 8}, "publisher")
			require.NoError(t, e)
			result, e := w.publishBatches(context.Background(), s, q, rows, 8, nil)
			require.NoError(t, e)
			require.Equal(t, 4, result.published)
			require.EqualValues(t, 4, w.step)
			expected := []string{}
			for _, i := range tc.want {
				expected = append(expected, fmt.Sprintf("http://h-%d.test/", i))
			}
			require.Equal(t, expected, s.published)
		})
	}
}

func TestHostDeferredWindowDoesNotInventRunnableCandidates(t *testing.T) {
	ctx := context.Background()
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 8
	p.Maximum = 8
	p.QueueHardLimit = 32
	p.RefillBatch = 16
	p.CandidateWindow = 16
	c, e := flow.New(flow.WithBroker(ctx, flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})), t.Name(), p, nil)
	require.NoError(t, e)
	defer c.Close()
	s, e := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, e)
	defer s.Close()
	for i := 0; i < 2; i++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://busy.test/%d", i)}))
	}
	q, e := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "deferred", MaxAttempts: 3})
	require.NoError(t, e)
	defer q.(interface{ Close() error }).Close()
	q.(interface {
		SetOriginAdmission(*flow.Controller, int, int, int)
	}).SetOriginAdmission(c, 1, 16, 32)
	body, e := json.Marshal(message.FetcherRequest{URI: "http://busy.test/already", RequestID: types.NewV4()})
	require.NoError(t, e)
	require.NoError(t, q.Put(types.Message{MessageType: types.FetcherRequestType, Message: body}, 0))
	w, e := New(Params{Store: s, Output: q, Strategy: "breadth_first", BatchSize: 16, Window: 16}, "publisher")
	require.NoError(t, e)
	w.SetFlow(c, p)
	require.Nil(t, w.Wakeup(), "ordinary refills must retain polling rather than trigger extra maintenance per completion")
	require.NoError(t, w.publishReady(ctx))
	snapshot := c.Snapshot()
	require.Equal(t, 2, snapshot.Dispatch.HostDeferred)
	require.NotNil(t, w.Wakeup(), "host-deferred publication needs prompt capacity notification")
	c.ReportDispatch(0, 0, 0, 0, false, "fetch queue hard limit")
	require.Nil(t, w.Wakeup(), "a shared or queue limit must not retain a stale host wakeup")
	require.Zero(t, snapshot.Dispatch.Eligible)
	require.Equal(t, "host admission capacity", snapshot.Dispatch.Reason)
	require.False(t, snapshot.Runnable)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["reserved"])
	require.Zero(t, w.step)
}

func TestPublicationShareDoesNotFollowSkewedPhysicalLookahead(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			storage := &orderedBatchStore{rejected: map[string]bool{}}
			w, err := New(Params{Store: storage, Output: acceptingBatchQueue{}, Strategy: strategy, BatchSize: 128, LowWater: 128, Window: 1024}, "publisher")
			require.NoError(t, err)
			rows := []frontier.Candidate{}
			repeatedURIs := map[string]bool{}
			for i := 0; i < 1000; i++ {
				host := fmt.Sprintf("skew-%04d.test", i)
				uri := "http://" + host + "/"
				repeated := i >= 200
				rows = append(rows, frontier.Candidate{Request: message.FetcherRequest{URI: uri, Host: host}, Sequence: int64(i + 1), Repeated: repeated})
				repeatedURIs[uri] = repeated
			}
			result, err := w.publishBatches(context.Background(), storage, acceptingBatchQueue{}, rows, 100, nil)
			require.NoError(t, err)
			require.Equal(t, 100, result.published)
			repeated := 0
			for _, uri := range storage.published {
				if repeatedURIs[uri] {
					repeated++
				}
			}
			require.Equal(t, 10, repeated, "physical lookahead composition replaced configured publication share")
		})
	}
}

type staleHintBatchStore struct{ orderedBatchStore }

func (s *staleHintBatchStore) ReserveBatch(_ context.Context, rows []frontier.Candidate) ([]frontier.Candidate, error) {
	for i, row := range rows {
		if row.Request.URI == "https://a.test/finished" {
			return rows[:i], frontier.ErrStaleCandidate
		}
	}
	return rows, nil
}
func TestPublicationContinuesAfterCompletedSelectionHint(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			ctx := context.Background()
			controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
			require.NoError(t, err)
			defer controller.Close()
			storage := &staleHintBatchStore{}
			output := acceptingBatchQueue{}
			w, err := New(Params{Store: storage, Output: output, Flow: controller, Strategy: strategy, BatchSize: 2, LowWater: 4, Window: 4}, "publisher")
			require.NoError(t, err)
			rows := []frontier.Candidate{
				{Sequence: 1, State: "pending", Request: message.FetcherRequest{URI: "https://a.test/finished", Host: "a.test"}},
				{Sequence: 2, State: "pending", Request: message.FetcherRequest{URI: "https://b.test/ready", Host: "b.test"}},
			}
			result, err := w.publishBatches(ctx, storage, output, rows, 2, nil)
			require.NoError(t, err)
			require.Equal(t, 1, result.published)
			require.Equal(t, 1, result.rejected)
			require.Equal(t, []string{"https://b.test/ready"}, storage.published)
			require.EqualValues(t, 1, controller.Snapshot().Counters["selection_stale"])
		})
	}
}
