package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// A cleanup can invalidate the outbox snapshot used to prepare a terminal
// acknowledgment. The worker calls EndTransaction once, so the queue must
// refresh that snapshot rather than orphaning its durable lease and permit.
type changedAckBackend struct {
	pageBackend
	changed atomic.Bool
}

func TestTerminalAcknowledgmentRefreshesConcurrentOutboxWrite(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, MaxAttempts: 3}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var active atomic.Int64
	q.SetDispatchGate(func(context.Context) (func(), error) {
		active.Add(1)
		return func() { active.Add(-1) }, nil
	})
	if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://concurrent-ack.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	m := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	_, _, ref, err := q.pageDelivery(m, "identify")
	if err != nil {
		t.Fatal(err)
	}
	b := q.backends[0].(*SpinePageBackend)
	entered, release := make(chan struct{}), make(chan struct{})
	blockDone := make(chan error, 1)
	go func() {
		blockDone <- b.Store.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error {
			close(entered)
			<-release
			return nil
		}}).err
	}()
	<-entered
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	waitQueued := func(n int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for len(b.Store.writes) < n {
			if time.Now().After(deadline) {
				t.Fatal("outbox writer did not reach owner")
			}
			time.Sleep(time.Millisecond)
		}
	}
	saved := make(chan error, 1)
	go func() { saved <- b.SaveDelivery(ctx, ref.PageSequence, ref.PageSlot, m.ID, nil) }()
	waitQueued(1)
	finished := make(chan error, 1)
	m.Attempts = 2
	go func() { finished <- q.EndTransaction(m, false) }()
	waitQueued(2)
	close(release)
	if err = <-blockDone; err != nil {
		t.Fatal(err)
	}
	if err = <-saved; err != nil {
		t.Fatal(err)
	}
	if err = <-finished; err != nil {
		t.Fatal("stale terminal snapshot was not refreshed", err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || counts["failed"] != 1 || active.Load() != 0 {
		t.Fatal("terminal conflict lost failure or execution ownership", counts, active.Load(), err)
	}
}

func TestAcknowledgmentUsesSanitizedReferrerAfterConcurrentCleanup(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, MaxAttempts: 3}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	request := message.FetcherRequest{URI: "http://allowed-cleanup-child.test/", Origin: "http://blocked-cleanup-referrer.test/", ScopeRoot: "http://blocked-cleanup-referrer.test/", Depth: 3, Hops: 2}
	if _, err = q.Discover(ctx, []message.FetcherRequest{request}, true); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	m := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	if _, err = policy.Trigger(request.Origin, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	w, node, ref, err := q.pageDelivery(m, "identify")
	if err != nil {
		t.Fatal(err)
	}
	// The worker retains its original delivery while cleanup sanitizes both
	// authoritative storage and the owner's cached request.
	if _, _, err = q.cleanRetryReferences(m, w, node, ref); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(m, false); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || counts["pending_and_active"] != 1 {
		t.Fatal("cleanup discarded an allowed retry", counts, err)
	}
	q.PauseDispatch(false)
	next := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	if next.ID != m.ID || next.Attempts != 1 {
		t.Fatal("cleanup changed retry identity")
	}
	if err = q.EndTransaction(next, true); err != nil {
		t.Fatal(err)
	}
}

func TestAcknowledgmentReleasesOwnershipAfterCleanupRemovedPage(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, MaxAttempts: 3}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var active atomic.Int64
	q.SetDispatchGate(func(context.Context) (func(), error) {
		active.Add(1)
		return func() { active.Add(-1) }, nil
	})
	uri := "http://removed-before-ack.test/"
	if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: uri}}, true); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	m := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	_, node, ref, err := q.pageDelivery(m, "identify")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger(uri, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	// Physical cleanup may finish before the worker returns its canceled input.
	if _, err = q.backends[node].Complete(ctx, ref.PageSequence, []int{ref.PageSlot}); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(m, false); err != nil {
		t.Fatal("removed blocked page stranded ownership", err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || active.Load() != 0 {
		t.Fatal("removed page retained ownership", counts, active.Load(), err)
	}
}

func (b *changedAckBackend) conflict() error {
	if b.changed.CompareAndSwap(false, true) {
		return protection.ErrChanged
	}
	return nil
}
func (b *changedAckBackend) RetryDelivery(ctx context.Context, seq int64, slot int, id string, attempt int) error {
	if err := b.conflict(); err != nil {
		return err
	}
	return b.pageBackend.RetryDelivery(ctx, seq, slot, id, attempt)
}
func (b *changedAckBackend) FailDelivery(ctx context.Context, seq int64, slot int, id string, w Work, attempt int) error {
	if err := b.conflict(); err != nil {
		return err
	}
	return b.pageBackend.FailDelivery(ctx, seq, slot, id, w, attempt)
}
func (b *changedAckBackend) Complete(ctx context.Context, seq int64, slots []int) (bool, error) {
	if err := b.conflict(); err != nil {
		return false, err
	}
	return b.pageBackend.Complete(ctx, seq, slots)
}

func TestAcknowledgmentRefreshesProtectionConflictWithoutLosingOwnership(t *testing.T) {
	for _, mode := range []string{"retry", "terminal", "success"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, MaxAttempts: 3}, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			var active atomic.Int64
			q.SetDispatchGate(func(context.Context) (func(), error) {
				active.Add(1)
				return func() { active.Add(-1) }, nil
			})
			if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://ack-conflict.test/"}}, true); err != nil {
				t.Fatal(err)
			}
			q.backends[0] = &changedAckBackend{pageBackend: q.backends[0]}
			if err = q.Start(); err != nil {
				t.Fatal(err)
			}
			m := readyGet(t, q.ReadyQueue)
			q.PauseDispatch(true)
			if mode == "terminal" {
				m.Attempts = 2
			}
			err = q.EndTransaction(m, mode == "success")
			counts, countErr := q.Counts()
			if err != nil || countErr != nil || active.Load() != 0 || counts["leased"] != 0 {
				t.Fatalf("acknowledgment conflict stranded ownership: err=%v countErr=%v permits=%d leased=%d", err, countErr, active.Load(), counts["leased"])
			}
			if mode == "retry" {
				q.PauseDispatch(false)
				next := readyGet(t, q.ReadyQueue)
				q.PauseDispatch(true)
				if next.ID != m.ID || next.Attempts != 1 {
					t.Fatal("retry changed identity or attempt")
				}
				if err = q.EndTransaction(next, true); err != nil && !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			}
		})
	}
}
