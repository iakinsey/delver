package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

// Share the receiver's existing whole-pass bound without splitting source events.
const reportProjectionTargetRows = 512

// ReadReportSource returns a bounded immutable prefix and its exact consumed
// position. Purged gaps advance the cursor without scanning retained history.
func (s *SpineStore) ReadReportSource(ctx context.Context, after uint64, limit int) (updates []report.SourceReport, through uint64, err error) {
	return s.readReportSourceBudget(ctx, after, limit, reportProjectionTargetRows, maximumPageEventBytes, true)
}

// The coordinator passes its remaining whole-transaction budget to each owner.
// Do not repeatedly decode full prefixes from owners whose input cannot fit.
// A public single-source read retains its existing first-event behavior.
func (s *SpineStore) readReportSourceBudget(ctx context.Context, after uint64, limit, rowBudget, byteBudget int, allowFirst bool) (updates []report.SourceReport, through uint64, err error) {
	through = after
	if limit < 1 || limit > 128 || rowBudget < 1 || rowBudget > reportProjectionTargetRows || byteBudget < 1 || byteBudget > maximumPageEventBytes {
		return nil, after, errors.New("bounded report source read required")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	view, err := s.acquireView()
	if err != nil {
		return nil, after, err
	}
	defer view.reader.release()
	if after >= view.Next {
		return nil, after, errors.New("report cursor exceeds committed source")
	}
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('e', after+1), UpperBound: spineKey('e', view.Next)})
	if err != nil {
		return nil, after, err
	}
	defer iter.Close()
	bytes, rows := 0, 0
	for iter.First(); iter.Valid() && len(updates) < limit; iter.Next() {
		if err = ctx.Err(); err != nil {
			return nil, after, err
		}
		if rows >= rowBudget || bytes >= byteBudget {
			markNativeProjectionBudget(ctx)
			break
		}
		raw := iter.Value()
		if len(iter.Key()) != 9 || len(raw) > maximumPageEventBytes {
			return nil, after, errors.New("oversized report input")
		}
		if bytes+len(raw) > byteBudget && !(allowFirst && len(updates) == 0) {
			markNativeProjectionBudget(ctx)
			break
		}
		var event ReportEffect
		s.projectionDecodeAttempts.Add(1)
		s.projectionDecodedBytes.Add(int64(len(raw)))
		if err = json.Unmarshal(raw, &event); err != nil {
			return nil, after, err
		}
		if event.Sequence != binary.BigEndian.Uint64(iter.Key()[1:]) || event.Sequence <= after || event.Sequence >= view.Next {
			return nil, after, errors.New("report source sequence mismatch")
		}
		n := report.SourceReportRows(report.SourceReport{Traps: event.Traps, URLRemovals: event.URLRemovals, AccountURLs: event.AccountURLs, URLChanges: event.URLChanges, Edges: event.Edges, Visited: event.Visited, Record: event.Record, Repeated: event.Repeated})
		s.projectionDecodedRows.Add(int64(n))
		if !allowFirst && n > reportProjectionTargetRows {
			return nil, after, errors.New("native report event exceeds bounded projection pass")
		}
		if rows+n > rowBudget && !(allowFirst && len(updates) == 0) {
			markNativeProjectionBudget(ctx)
			break
		}
		rows += n
		bytes += len(raw)
		through = event.Sequence
		updates = append(updates, report.SourceReport{Traps: event.Traps, URLRemovals: event.URLRemovals, AccountURLs: event.AccountURLs, URLChanges: event.URLChanges, Sequence: int64(event.Sequence), Edges: event.Edges, Visited: event.Visited, Record: event.Record, Repeated: event.Repeated})
	}
	if err = iter.Error(); err != nil {
		return nil, after, err
	}
	if !iter.Valid() {
		through = view.Next - 1
	} else if len(updates) == limit {
		markNativeProjectionBudget(ctx)
	}
	return
}

// ProjectReportPass is invoked by existing maintenance, not another scheduler.
// Receiver state and cursor are committed together before disposable source GC.
// It performs one bounded projection transaction and one bounded retirement.
func (s *SpineStore) ProjectReportPass(ctx context.Context, receiver *report.Store, source string) (through uint64, remaining uint64, err error) {
	if receiver == nil {
		return 0, 0, errors.New("report receiver required")
	}
	if err = s.bindURLAccountingProjection(receiver, source); err != nil {
		return 0, 0, err
	}
	head, e := s.urlRemovalHead(ctx)
	if e != nil {
		return 0, 0, e
	}
	if head > 0 {
		position, e := receiver.ReportSourceCheckpoint(ctx, source+"/url-removals")
		if e != nil {
			return 0, 0, e
		}
		retired, e := s.urlRemovalRetired(ctx)
		if e != nil {
			return 0, 0, e
		}
		if uint64(position) < head || retired < head {
			debt, e := s.projectURLRemovalPass(ctx)
			normal, nerr := receiver.ReportSourceCheckpoint(ctx, source)
			if e != nil {
				return 0, debt, e
			}
			if nerr != nil {
				return 0, debt, nerr
			}
			return uint64(normal), debt + s.view.Load().Next - 1 - uint64(normal), nil
		}
	}
	at := time.Now()
	after, err := receiver.ReportSourceCheckpoint(ctx, source)
	s.projectionCursorNS.Add(time.Since(at).Nanoseconds())
	if err != nil {
		return 0, 0, err
	}
	advanceReportPosition(&s.projectionReceivedSequence, uint64(after))
	at = time.Now()
	updates, through, err := s.ReadReportSource(ctx, uint64(after), 128)
	s.projectionReadNS.Add(time.Since(at).Nanoseconds())
	if err != nil {
		return 0, 0, err
	}
	if through > uint64(after) {
		at = time.Now()
		committed, e := receiver.ApplyReportSource(ctx, source, after, int64(through), updates)
		s.projectionWriteNS.Add(time.Since(at).Nanoseconds())
		if e != nil {
			return 0, 0, e
		}
		through = uint64(committed)
		advanceReportPosition(&s.projectionReceivedSequence, through)
	}
	at = time.Now()
	retired, _, err := s.RetireReportEffects(ctx, through)
	s.projectionRetireNS.Add(time.Since(at).Nanoseconds())
	if err != nil {
		return through, 0, err
	}
	return through, s.view.Load().Next - 1 - retired, nil
}

// An observed durable checkpoint can advance but never regress due to an older
// concurrent reader. These counters do not acknowledge or change durable work.
func advanceReportPosition(position *atomic.Uint64, through uint64) {
	for prior := position.Load(); prior < through; prior = position.Load() {
		if position.CompareAndSwap(prior, through) {
			return
		}
	}
}

// Sequence lag is an upper bound on report debt, not a count of records or rows:
// scheduling-only pages share the sequence space. Reading it performs no IO.
func (s *SpineStore) reportProjectionLag() (receiverLag, retirementLag uint64) {
	tail := s.view.Load().Next - 1
	received := min(tail, s.projectionReceivedSequence.Load())
	retired := min(received, s.projectionRetiredSequence.Load())
	return tail - received, received - retired
}
