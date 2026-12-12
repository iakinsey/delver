package application

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"github.com/iakinsey/delver/worker/frontierworker"
	"github.com/stretchr/testify/require"
)

func (q *diagnosisQueue) PublicationChanges() <-chan struct{} {
	if source, ok := q.Queue.(interface{ PublicationChanges() <-chan struct{} }); ok {
		return source.PublicationChanges()
	}
	return nil
}
func (w *diagnosisWorker) Wakeup() <-chan struct{} {
	if source, ok := w.Worker.(interface{ Wakeup() <-chan struct{} }); ok {
		return source.Wakeup()
	}
	return nil
}

func TestPublicationInstrumentationPreservesNativeHostNotifications(t *testing.T) {
	p := flow.Default()
	p.Mode, p.Concurrency, p.Maximum = "fixed", 4, 8
	c, err := flow.New(context.Background(), t.Name(), p, nil)
	require.NoError(t, err)
	defer c.Close()
	q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "instrumented", MaxAttempts: 3})
	require.NoError(t, err)
	defer q.(interface{ Close() error }).Close()
	q.(interface {
		SetOriginAdmission(*flow.Controller, int, int, int)
	}).SetOriginAdmission(c, 2, 16, 64)
	w := &frontierworker.Worker{Kind: "publisher", Params: frontierworker.Params{Flow: c, Output: &diagnosisQueue{Queue: q}}}
	wrapped := worker.Protect(&diagnosisWorker{Worker: w}, nil, false)
	source := wrapped.(interface{ Wakeup() <-chan struct{} })
	require.Nil(t, source.Wakeup())
	c.ReportHostDeferred(1)
	actual := q.(interface{ PublicationChanges() <-chan struct{} }).PublicationChanges()
	require.NotNil(t, actual)
	require.Equal(t, actual, source.Wakeup(), "instrumentation must measure the same native job notifications")
	c.ReportDispatch(0, 0, 0, 0, true, "no pending work")
	require.Nil(t, source.Wakeup())
}

// Preserve optional production capabilities while measuring the same pipeline.
func (s *rpsMeasuredStore) ReserveBatch(ctx context.Context, rows []frontier.Candidate) (out []frontier.Candidate, err error) {
	err = s.times.measure(ctx, s.caller+".reserve_batch", func() error { out, err = s.Store.ReserveBatch(ctx, rows); return err })
	return
}
func (s *rpsMeasuredStore) PublishedBatch(ctx context.Context, rows []frontier.Candidate) (n int, err error) {
	err = s.times.measure(ctx, s.caller+".published_batch", func() error { n, err = s.Store.PublishedBatch(ctx, rows); return err })
	return
}
func (q *diagnosisQueue) PutBatchContext(ctx context.Context, messages []types.Message, priority int) (out []queue.EnqueueResult, err error) {
	err = q.times.measure(ctx, "publish.enqueue_batch", func() error {
		if target, ok := q.Queue.(interface {
			PutBatchContext(context.Context, []types.Message, int) ([]queue.EnqueueResult, error)
		}); ok {
			out, err = target.PutBatchContext(ctx, messages, priority)
			return err
		}
		for _, m := range messages {
			if err := queue.PutContext(ctx, q.Queue, m, priority); err != nil {
				return err
			}
			out = append(out, queue.EnqueueResult{Committed: true})
		}
		return nil
	})
	return
}
func (q *diagnosisQueue) PublicationReady(r message.FetcherRequest) (bool, error) {
	if target, ok := q.Queue.(interface {
		PublicationReady(message.FetcherRequest) (bool, error)
	}); ok {
		return target.PublicationReady(r)
	}
	return true, nil
}

func (q *diagnosisQueue) PublicationOriginCapacity(origin string) (int, error) {
	if target, ok := q.Queue.(interface{ PublicationOriginCapacity(string) (int, error) }); ok {
		return target.PublicationOriginCapacity(origin)
	}
	return int(^uint(0) >> 1), nil
}

func (s *rpsMeasuredStore) ScanOriginPublicationCandidates(ctx context.Context, strategy, last string, cursor frontier.ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (page frontier.CandidatePage, err error) {
	err = s.times.measure(ctx, s.caller+".selection", func() error {
		page, err = s.Store.ScanOriginPublicationCandidates(ctx, strategy, last, cursor, limit, wanted, ready, capacity)
		return err
	})
	return
}
func (q *diagnosisQueue) TryPublication(r message.FetcherRequest) (func(), bool, error) {
	if target, ok := q.Queue.(interface {
		TryPublication(message.FetcherRequest) (func(), bool, error)
	}); ok {
		return target.TryPublication(r)
	}
	return func() {}, true, nil
}
func (q *diagnosisQueue) PublicationState() (int64, int64, error) {
	if target, ok := q.Queue.(interface{ PublicationState() (int64, int64, error) }); ok {
		return target.PublicationState()
	}
	n := q.Queue.Len()
	return n, n, nil
}
