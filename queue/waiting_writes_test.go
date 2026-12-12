package queue

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

func waitingQueue(t *testing.T) *crawlQueue {
	t.Helper()
	base, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "q"), CrawlID: "group", MaxAttempts: 3})
	require.NoError(t, err)
	q := base.(*crawlQueue)
	t.Cleanup(func() { require.NoError(t, q.Close()) })
	return q
}
func awaitWaiting(t *testing.T, q *crawlQueue, n int) {
	t.Helper()
	require.Eventually(t, func() bool { q.waiting.Lock(); defer q.waiting.Unlock(); return len(q.waiting.jobs) == n }, time.Second, time.Millisecond)
}
func startWaitingLeader(t *testing.T, q *crawlQueue) <-chan error {
	t.Helper()
	q.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- q.updateCount(context.Background(), 1, func(tx *badger.Txn) error { return tx.Set([]byte("leader"), []byte("value")) })
	}()
	require.Eventually(t, func() bool { q.waiting.Lock(); defer q.waiting.Unlock(); return q.waiting.running }, time.Second, time.Millisecond)
	return done
}
func TestWaitingQueueWritesShareSynchronousCommit(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	const count = 24
	var wg sync.WaitGroup
	failures := make(chan error, count)
	for n := 0; n < count; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			failures <- q.Put(crawlRequest(t, fmt.Sprintf("http://fixture.test/%d", n)), 0)
		}(n)
	}
	awaitWaiting(t, q, count)
	require.Zero(t, q.commits.Load(), "callers must not acknowledge uncommitted writes")
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	wg.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, q.commits.Load())
	require.EqualValues(t, count, q.waiting.grouped.Load())
	counts, err := q.Counts()
	require.NoError(t, err)
	require.EqualValues(t, count, counts["pending"])
	require.NoError(t, q.db.View(func(tx *badger.Txn) error { _, err := tx.Get([]byte("leader")); return err }))
}
func TestWaitingQueueCallbackFailureRollsBackBeforeIndividualRetry(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	expected := errors.New("synthetic callback failure")
	var goodCalls, badCalls atomic.Int32
	good := make(chan error, 1)
	bad := make(chan error, 1)
	go func() {
		good <- q.updateCount(context.Background(), 1, func(tx *badger.Txn) error { goodCalls.Add(1); return tx.Set([]byte("good"), []byte("kept")) })
	}()
	awaitWaiting(t, q, 1)
	go func() {
		bad <- q.updateCount(context.Background(), 1, func(tx *badger.Txn) error {
			badCalls.Add(1)
			if err := tx.Set([]byte("bad"), []byte("must roll back")); err != nil {
				return err
			}
			return expected
		})
	}()
	awaitWaiting(t, q, 2)
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	require.NoError(t, <-good)
	require.ErrorIs(t, <-bad, expected)
	require.EqualValues(t, 2, goodCalls.Load())
	require.EqualValues(t, 2, badCalls.Load())
	require.NoError(t, q.db.View(func(tx *badger.Txn) error {
		_, err := tx.Get([]byte("good"))
		if err != nil {
			return err
		}
		_, err = tx.Get([]byte("bad"))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
}
func TestWaitingQueueCanceledWriterCannotCommit(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- q.updateCount(ctx, 1, func(tx *badger.Txn) error { calls.Add(1); return tx.Set([]byte("canceled"), []byte("never")) })
	}()
	awaitWaiting(t, q, 1)
	cancel()
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	require.ErrorIs(t, <-done, context.Canceled)
	require.Zero(t, calls.Load())
}
func TestWaitingQueueRespectsRecordBatchBound(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	done := make(chan error, 3)
	for n, weight := range []int{64, 65, 1} {
		go func(n, weight int) {
			done <- q.updateCount(context.Background(), weight, func(tx *badger.Txn) error { return tx.Set([]byte(fmt.Sprintf("row-%d", n)), []byte("value")) })
		}(n, weight)
		awaitWaiting(t, q, n+1)
	}
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	for n := 0; n < 3; n++ {
		require.NoError(t, <-done)
	}
	require.EqualValues(t, 3, q.commits.Load(), "64 cannot share a batch with 65; 65 and 1 can")
}

func TestWaitingQueueSplitsOversizedCombinedTransaction(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	// Long keys count toward the transaction budget regardless of the value-log
	// threshold. Each callback fits alone; their combined transaction does not.
	const keyBytes = 50_000
	prefix := strings.Repeat("k", keyBytes)
	perWrite := int(q.db.MaxBatchSize()/(2*keyBytes)) + 2
	key := func(n, i int) []byte { return []byte(fmt.Sprintf("%s-%d-%06d", prefix, n, i)) }
	done := make(chan error, 2)
	for n := 0; n < 2; n++ {
		go func(n int) {
			done <- q.updateCount(context.Background(), 1, func(tx *badger.Txn) error {
				for i := 0; i < perWrite; i++ {
					if err := tx.Set(key(n, i), []byte("value")); err != nil {
						return err
					}
				}
				return nil
			})
		}(n)
		awaitWaiting(t, q, n+1)
	}
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	for n := 0; n < 2; n++ {
		require.NoError(t, <-done)
	}
	require.EqualValues(t, 3, q.commits.Load())
	require.NoError(t, q.db.View(func(tx *badger.Txn) error {
		for n := 0; n < 2; n++ {
			for i := 0; i < perWrite; i++ {
				_, err := tx.Get(key(n, i))
				if err != nil {
					return err
				}
			}
		}
		return nil
	}))
}

func TestWaitingQueueSingleFailureIsNotRetried(t *testing.T) {
	q := waitingQueue(t)
	leader := startWaitingLeader(t, q)
	expected := errors.New("single failed callback")
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- q.updateCount(context.Background(), 1, func(tx *badger.Txn) error { calls.Add(1); return expected })
	}()
	awaitWaiting(t, q, 1)
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	require.ErrorIs(t, <-done, expected)
	require.EqualValues(t, 1, calls.Load())
}

func TestWaitingQueueWritesRemainBehindProtectionCleanupFence(t *testing.T) {
	q := waitingQueue(t)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	q.SetProtection(policy)
	leader := startWaitingLeader(t, q)
	blocked, allowed := make(chan error, 1), make(chan error, 1)
	go func() { blocked <- q.Put(crawlRequest(t, "https://blocked.test/a"), 0) }()
	awaitWaiting(t, q, 1)
	go func() { allowed <- q.Put(crawlRequest(t, "https://allowed.test/b"), 0) }()
	awaitWaiting(t, q, 2)
	_, err = policy.Trigger("https://blocked.test/a", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	require.ErrorIs(t, policy.WaitWrites(ctx), context.DeadlineExceeded)
	cancel()
	q.writeMu.Unlock()
	require.NoError(t, <-leader)
	require.NoError(t, <-blocked)
	require.NoError(t, <-allowed)
	require.NoError(t, policy.WaitWrites(context.Background()))
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	require.NoError(t, q.PurgeMatching(context.Background(), match))
	require.NoError(t, q.VerifyNoMatches(context.Background(), match))
	// The existing queue contract silently suppresses blocked payloads.
	require.NoError(t, q.Put(crawlRequest(t, "https://blocked.test/a"), 0))
	require.NoError(t, q.VerifyNoMatches(context.Background(), match))
	counts, err := q.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["pending"])
}
