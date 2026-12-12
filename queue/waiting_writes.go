package queue

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v3"
)

const queueWriteBatchLimit = 128

type queueWrite struct {
	ctx     context.Context
	fn      func(*badger.Txn) error
	records int
	queued  time.Time
	done    chan error
}

type queueWaitingWrites struct {
	sync.Mutex
	running bool
	slots   chan struct{}
	jobs    []*queueWrite
	logical atomic.Uint64
	batches atomic.Uint64
	grouped atomic.Uint64
}

// Only writers already waiting behind an active synchronous commit are grouped.
// No timer delays the first writer. Every caller retains its lifetime/protection
// leases until its own result, including cancellation racing a commit.
func (s *crawlQueue) coalescedTransaction(ctx context.Context, records int, fn func(*badger.Txn) error) error {
	w := &s.waiting
	w.Lock()
	if w.slots == nil {
		w.slots = make(chan struct{}, queueWriteBatchLimit)
	}
	slots := w.slots
	w.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-slots }()
	w.logical.Add(1)
	w.Lock()
	if !w.running {
		w.running = true
		w.Unlock()
		err := s.transaction(func(tx *badger.Txn) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fn(tx)
		})
		w.Lock()
		if len(w.jobs) == 0 {
			w.running = false
		} else {
			go s.flushWaitingWrites()
		}
		w.Unlock()
		return err
	}
	job := &queueWrite{ctx: ctx, fn: fn, records: max(1, min(records, queueWriteBatchLimit)), queued: time.Now(), done: make(chan error, 1)}
	w.jobs = append(w.jobs, job)
	w.Unlock()
	return <-job.done
}

func (s *crawlQueue) flushWaitingWrites() {
	w := &s.waiting
	for {
		w.Lock()
		n, records := 0, 0
		for n < len(w.jobs) && records+w.jobs[n].records <= queueWriteBatchLimit {
			records += w.jobs[n].records
			n++
		}
		if n == 0 {
			w.running = false
			w.Unlock()
			return
		}
		jobs := append([]*queueWrite(nil), w.jobs[:n]...)
		copy(w.jobs, w.jobs[n:])
		for i := len(w.jobs) - n; i < len(w.jobs); i++ {
			w.jobs[i] = nil
		}
		w.jobs = w.jobs[:len(w.jobs)-n]
		w.Unlock()
		s.withWriter(func() error {
			if observer := s.observer.Load(); observer != nil {
				for _, job := range jobs {
					observer.Measure("request_queue_batch_wait", time.Since(job.queued))
				}
			}
			w.batches.Add(1)
			if len(jobs) > 1 {
				w.grouped.Add(uint64(len(jobs)))
			}
			callbackFailed := false
			skipped := make(map[*queueWrite]error)
			err := s.transactionLocked(func(tx *badger.Txn) error {
				for _, job := range jobs {
					if err := job.ctx.Err(); err != nil {
						skipped[job] = err
						continue
					}
					if err := job.fn(tx); err != nil {
						callbackFailed = true
						return err
					}
				}
				return nil
			})
			for _, job := range jobs {
				result := err
				if skip := skipped[job]; skip != nil {
					result = skip
				} else if callbackFailed && len(jobs) > 1 {
					// The callback aborted the transaction before commit. Re-run separately
					// under the same writer lock; never retry an ambiguous commit failure.
					if canceled := job.ctx.Err(); canceled != nil {
						result = canceled
					} else {
						result = s.transactionLocked(job.fn)
					}
				}
				job.done <- result
			}
			return nil
		})
	}
}
