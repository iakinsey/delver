package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// RetireReportEffects removes only report inputs already acknowledged in the
// receiving ledger. The existing shard writer owns the mutation; no global
// frontier/family writer is acquired. One pass deletes at most 128 records.
// The caller must obtain through from that shard's durable receiver checkpoint.
// This is disposable outbox reclamation, never protection purge. Reclamation
// is allowed to repeat after a power loss; work and receiver commits stay Sync.
func (s *SpineStore) RetireReportEffects(ctx context.Context, through uint64) (uint64, int, error) {
	if through == 0 {
		return 0, 0, nil
	}
	cursor, err := s.ReportRetirementCursor(ctx)
	if err != nil {
		return 0, 0, err
	}
	if cursor >= through {
		return cursor, 0, nil
	}
	task := s.newReportRetirement(ctx, through)
	result := s.submit(ctx, task.request)
	if result.err != nil {
		return 0, 0, result.err
	}
	advanceReportPosition(&s.projectionRetiredSequence, task.cursor)
	return task.cursor, task.removed, nil
}

// ReportRetirementCursor reads a committed snapshot without entering the writer.
func (s *SpineStore) ReportRetirementCursor(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	view, err := s.acquireView()
	if err != nil {
		return 0, err
	}
	defer view.reader.release()
	raw, c, err := view.reader.Get([]byte("projection/retired"))
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer c.Close()
	var cursor uint64
	err = json.Unmarshal(raw, &cursor)
	if err == nil {
		advanceReportPosition(&s.projectionRetiredSequence, cursor)
	}
	return cursor, err
}

// A single outstanding reclamation uses the existing owner mailbox. Only the
// receiver's already durable checkpoint is eligible. This is not a work ACK.
type reportRetirement struct {
	request         spineRequest
	queued, started time.Time
	cursor          uint64
	removed         int
	completed       atomic.Pointer[reportRetirementResult]
}
type reportRetirementResult struct {
	err      error
	finished time.Time
}

func (s *SpineStore) newReportRetirement(ctx context.Context, through uint64) *reportRetirement {
	task := &reportRetirement{queued: time.Now()}
	task.request = spineRequest{retire: true, apply: func(view *spineView, batch *pebble.Batch) error {
		task.started = time.Now()
		if through >= view.Next {
			return errors.New("report retirement exceeds committed source")
		}
		raw, c, err := s.readGet([]byte("projection/retired"))
		if err == nil {
			err = json.Unmarshal(raw, &task.cursor)
			c.Close()
			if err != nil {
				return err
			}
		} else if !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		if task.cursor >= through {
			return errSpineAlreadyCommitted
		}
		iter, err := s.db.NewIter(&pebble.IterOptions{LowerBound: spineKey('e', task.cursor+1), UpperBound: spineKey('e', through+1)})
		if err != nil {
			return err
		}
		defer iter.Close()
		progress := task.cursor
		for iter.First(); iter.Valid() && task.removed < 128; iter.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := iter.Key()
			if len(key) != 9 {
				return errors.New("invalid report effect key")
			}
			progress = binary.BigEndian.Uint64(key[1:])
			if err = batch.Delete(key, nil); err != nil {
				return err
			}
			task.removed++
		}
		if err = iter.Error(); err != nil {
			return err
		}
		if !iter.Valid() {
			progress = through
		} // Purged gaps are not pending work.
		encoded, err := json.Marshal(progress)
		if err != nil {
			return err
		}
		if err = batch.Set([]byte("projection/retired"), encoded, nil); err != nil {
			return err
		}
		if err = s.requireFormat(batch, 4); err != nil {
			return err
		}
		task.cursor = progress
		return nil
	}}
	return task
}

// pollReportRetirement never waits behind a foreground Sync. Actual end-to-end
// latency and debt remain visible independently of the report-pass timer.
func (s *SpineStore) pollReportRetirement(ctx context.Context, through uint64, observe func(string, time.Duration)) error {
	if s.closing.Load() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if task := s.pendingRetirement.Load(); task != nil {
		result := task.completed.Load()
		if result == nil {
			return nil
		}
		if !s.pendingRetirement.CompareAndSwap(task, nil) {
			return nil
		}
		if observe != nil {
			observe("frontier_retirement_total", result.finished.Sub(task.queued))
			if !task.started.IsZero() {
				observe("frontier_retirement_wait", task.started.Sub(task.queued))
				observe("frontier_retirement_service", result.finished.Sub(task.started))
			}
		}
		if result.err != nil {
			return result.err
		}
		advanceReportPosition(&s.projectionRetiredSequence, task.cursor)
	}
	cursor, err := s.ReportRetirementCursor(ctx)
	if err != nil || through <= cursor {
		return err
	}
	task := s.newReportRetirement(ctx, through)
	task.request.retirement = task
	task.request.ctx = ctx
	task.request.queued = task.queued
	task.request.done = make(chan spineResult, 1)
	if !s.pendingRetirement.CompareAndSwap(nil, task) {
		return nil
	}
	select {
	case <-s.done:
		s.pendingRetirement.CompareAndSwap(task, nil)
		return ErrClosed
	case s.retirements <- task.request:
		return nil
	default:
		// An existing synchronous administrative retirement owns this slot.
		s.pendingRetirement.CompareAndSwap(task, nil)
		return nil
	}
}

func (s *SpineStore) retirementPendingAge() time.Duration {
	if task := s.pendingRetirement.Load(); task != nil && task.completed.Load() == nil {
		return time.Since(task.queued)
	}
	return 0
}
