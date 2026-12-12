package report

import (
	"context"
	"database/sql"
	"runtime/trace"
	"sync"
	"time"
)

const maxWaitingWrites = 128

type reportWrite struct {
	ctx    context.Context
	db     *sql.DB
	fn     func(*sql.Tx) error
	done   chan error
	commit func(time.Duration)
}

type waitingWrites struct {
	sync.Mutex
	jobs    []*reportWrite
	running bool
	slots   chan struct{}
}

// Queue only concurrent callers. The first caller starts a writer immediately;
// there is no timer or intentional wait for a batch to fill.
func (s *Store) coalesced(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.coalescedCommitObserved(ctx, fn, nil)
}

func (s *Store) coalescedCommitObserved(ctx context.Context, fn func(*sql.Tx) error, commit func(time.Duration)) error {
	w := s.writer
	w.waiting.Lock()
	if w.waiting.slots == nil {
		w.waiting.slots = make(chan struct{}, maxWaitingWrites)
	}
	slots := w.waiting.slots
	w.waiting.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-slots }()
	w.waiting.Lock()
	if !w.waiting.running {
		w.waiting.running = true
		w.waiting.Unlock()
		// The uncontended path stays in the caller, including cancellation and
		// acknowledgment. Only callers that accumulated during it need a pump.
		w.Lock()
		err := transactionCommitObserved(ctx, s.db, fn, w.observeCommit(commit))
		if err == nil {
			w.coalescedCommittedCalls.Add(1)
		}
		w.Unlock()
		w.waiting.Lock()
		if len(w.waiting.jobs) == 0 {
			w.waiting.running = false
		} else {
			go w.flushWaiting()
		}
		w.waiting.Unlock()
		return err
	}
	job := &reportWrite{ctx: ctx, db: s.db, fn: fn, done: make(chan error, 1), commit: commit}
	w.waiting.jobs = append(w.waiting.jobs, job)
	w.waiting.Unlock()
	// A queued caller waits for commit/rollback, even when cancellation races a
	// commit. Returning early would release its protection write fence too soon.
	return <-job.done
}

// CommitPerformance counts physical SQL commit attempts separately from the
// logical callers sharing them. A failed attempt is not a committed caller.
// It covers the existing coalesced writer, not unrelated schema transactions.
func (s *Store) CommitPerformance() map[string]int64 {
	return map[string]int64{
		"report_wal_read_mark_active":              s.writer.checkpointMarkActive.Load(),
		"report_wal_prefix_passes":                 s.writer.checkpointPrefixPasses.Load(),
		"report_wal_full_barriers":                 s.writer.checkpointFullBarriers.Load(),
		"report_wal_unapplied_frames":              s.writer.checkpointUnapplied.Load(),
		"report_coalesced_commit_attempts":         s.writer.coalescedCommitAttempts.Load(),
		"report_native_progress_commit_attempts":   s.writer.nativeCommitAttempts.Load(),
		"report_native_progress_commits_over250ms": s.writer.nativeCommitOver250.Load(),
		"report_native_progress_commit_max_ns":     s.writer.nativeCommitMaxNS.Load(),
		"report_coalesced_committed_calls":         s.writer.coalescedCommittedCalls.Load(),
	}
}

func (w *ledgerWriter) observeCommit(observe func(time.Duration)) func(time.Duration) {
	w.nativeTxAdvanced = false
	return func(elapsed time.Duration) {
		if w.nativeTxAdvanced {
			w.nativeCommitAttempts.Add(1)
			if elapsed > 250*time.Millisecond {
				w.nativeCommitOver250.Add(1)
			}
			for {
				old := w.nativeCommitMaxNS.Load()
				if int64(elapsed) <= old || w.nativeCommitMaxNS.CompareAndSwap(old, int64(elapsed)) {
					break
				}
			}
		}
		w.coalescedCommitAttempts.Add(1)
		if observe != nil {
			observe(elapsed)
		}
	}
}

func transaction(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	return transactionCommitObserved(ctx, db, fn, nil)
}

func transactionCommitObserved(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error, commit func(time.Duration)) error {
	region := trace.StartRegion(ctx, "report_transaction")
	defer region.End()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	body := trace.StartRegion(ctx, "report_sql_body")
	err = fn(tx)
	body.End()
	if err != nil {
		return err
	}
	committing := trace.StartRegion(ctx, "report_commit")
	defer committing.End()
	if commit == nil {
		return tx.Commit()
	}
	at := time.Now()
	err = tx.Commit()
	commit(time.Since(at))
	return err
}

func (w *ledgerWriter) flushWaiting() {
	for {
		w.waiting.Lock()
		jobs := w.waiting.jobs
		w.waiting.jobs = nil
		if len(jobs) == 0 {
			w.waiting.running = false
			w.waiting.Unlock()
			return
		}
		w.waiting.Unlock()
		w.Lock()
		failedStatement := false
		skipped := map[*reportWrite]error{}
		err := transactionCommitObserved(context.Background(), jobs[0].db, func(tx *sql.Tx) error {
			for _, job := range jobs {
				if err := job.ctx.Err(); err != nil {
					skipped[job] = err
					continue
				}
				if err := job.fn(tx); err != nil {
					failedStatement = true
					return err
				}
			}
			return nil
		}, w.observeCommit(func(elapsed time.Duration) {
			for _, job := range jobs {
				if job.commit != nil && skipped[job] == nil {
					job.commit(elapsed)
				}
			}
		}))
		for _, job := range jobs {
			result := err
			if skipped[job] != nil {
				result = skipped[job]
			}
			if failedStatement && job.ctx.Err() == nil {
				// The shared transaction rolled back completely. Preserve ordinary
				// per-call error semantics when one statement/caller failed.
				result = transactionCommitObserved(job.ctx, job.db, job.fn, w.observeCommit(job.commit))
			}
			if result == nil {
				w.coalescedCommittedCalls.Add(1)
			}
			job.done <- result
		}
		w.Unlock()
	}
}
