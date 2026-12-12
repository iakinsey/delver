package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

type SpineReportSource struct {
	Store  *SpineStore
	Source string
}

// ProjectReportSourcesPass gathers already available input from the existing
// owners for ONE bounded receiver transaction. The caller rotates source order
// between passes. Work commits remain independent; this is only report IO.
func ProjectReportSourcesPass(ctx context.Context, receiver *report.Store, sources []SpineReportSource) (uint64, error) {
	return projectReportSourcesPassMode(ctx, receiver, sources, nil, false)
}

func projectReportSourcesPass(ctx context.Context, receiver *report.Store, sources []SpineReportSource, observe func(string, time.Duration)) (uint64, error) {
	return projectReportSourcesPassMode(ctx, receiver, sources, observe, true)
}
func projectReportSourcesPassMode(ctx context.Context, receiver *report.Store, sources []SpineReportSource, observe func(string, time.Duration), asynchronous bool) (uint64, error) {
	var stages [5]time.Duration
	defer func() {
		if observe != nil {
			for i, name := range []string{"frontier_projection_cursor", "frontier_projection_read", "frontier_projection_packing", "frontier_projection_write", "frontier_projection_retire"} {
				if stages[i] > 0 {
					observe(name, stages[i])
				}
			}
		}
	}()
	if receiver == nil || len(sources) < 1 || len(sources) > 8 {
		return 0, errors.New("bounded native report owners required")
	}
	batches := make([]report.SourceReportBatch, 0, len(sources))
	selected := make([]SpineReportSource, 0, len(sources))
	rows, events, totalBytes := 0, 0, 0
	applied := make(map[string]int64, len(sources))
	seen := make(map[string]bool, len(sources))
	for _, source := range sources {
		if source.Store == nil || seen[source.Source] {
			return 0, errors.New("unique report source owners required")
		}
		seen[source.Source] = true
	}
	cursorStarted := time.Now()
	names := make([]string, len(sources))
	for i, source := range sources {
		names[i] = source.Source
	}
	checkpoints, cursorErr := receiver.ReportSourceCheckpoints(ctx, names)
	cursorElapsed := time.Since(cursorStarted)
	stages[0] += cursorElapsed
	sources[0].Store.projectionCursorNS.Add(cursorElapsed.Nanoseconds())
	if cursorErr != nil {
		return 0, cursorErr
	}
	needsCommit := false
	for _, source := range sources {
		remainingRows := reportProjectionTargetRows - rows
		remainingBytes := maximumPageEventBytes - (16 << 10) - totalBytes
		remainingEvents := 128 - events
		if remainingRows <= 0 || remainingBytes <= 0 || remainingEvents <= 0 {
			markNativeProjectionBudget(ctx)
			break
		}
		at := time.Now()
		after := checkpoints[source.Source]
		var elapsed time.Duration
		advanceReportPosition(&source.Store.projectionReceivedSequence, uint64(after))
		applied[source.Source] = after
		at = time.Now()
		// The first event may contain storage-only fields absent from the
		// receiver payload. Decode it before checking its exact encoded budget;
		// otherwise a legal large head could be deferred forever.
		updates, through, e := source.Store.readReportSourceBudget(ctx, uint64(after), min(remainingEvents, max(1, 128/len(sources))), remainingRows, remainingBytes, rows == 0 && events == 0)
		elapsed = time.Since(at)
		stages[1] += elapsed
		source.Store.projectionReadNS.Add(elapsed.Nanoseconds())
		if e != nil {
			return 0, e
		}
		packingAt := time.Now()
		keep := 0
		for _, u := range updates {
			n := report.SourceReportRows(u)
			raw, e := json.Marshal(u)
			if e != nil {
				return 0, e
			}
			if rows+n > reportProjectionTargetRows || events+1 > 128 || totalBytes+len(raw) > maximumPageEventBytes-(16<<10) {
				markNativeProjectionBudget(ctx)
				break
			}
			rows += n
			events++
			totalBytes += len(raw)
			keep++
		}
		stages[2] += time.Since(packingAt)
		if keep < len(updates) {
			if keep == 0 {
				if rows == 0 && events == 0 {
					return 0, errors.New("native report event exceeds bounded projection pass")
				}
				continue
			}
			updates = updates[:keep]
			through = uint64(updates[keep-1].Sequence)
		}
		needsCommit = needsCommit || int64(through) > after
		batches = append(batches, report.SourceReportBatch{Source: source.Source, After: after, Through: int64(through), Updates: updates})
		selected = append(selected, source)
	}
	// Retire only the checkpoint that was already durable when this pass began.
	// Administrative callers join reclamation. The ordinary worker submits one
	// bounded owner turn without joining foreground Sync; separate completion
	// timings and outstanding sequence gaps expose that physical work.
	// Newly acknowledged input remains explicit debt until the next bounded pass.
	type result struct {
		debt    uint64
		err     error
		elapsed time.Duration
	}
	done := make(chan result, len(selected))
	var wg sync.WaitGroup
	for _, source := range selected {
		if asynchronous {
			started := time.Now()
			if err := source.Store.pollReportRetirement(ctx, uint64(applied[source.Source]), observe); err != nil {
				return 0, err
			}
			through, err := source.Store.ReportRetirementCursor(ctx)
			if err != nil {
				return 0, err
			}
			done <- result{debt: source.Store.view.Load().Next - 1 - through, elapsed: time.Since(started)}
			continue
		}
		wg.Add(1)
		go func(source SpineReportSource, prior uint64) {
			defer wg.Done()
			started := time.Now()
			through, _, err := source.Store.RetireReportEffects(ctx, prior)
			if err != nil {
				done <- result{err: err, elapsed: time.Since(started)}
				return
			}
			done <- result{debt: source.Store.view.Load().Next - 1 - through, elapsed: time.Since(started)}
		}(source, uint64(applied[source.Source]))
	}

	var e error
	if needsCommit {
		markNativeProjectionActive(ctx)
		// Attribute one receiver offer to the rotating coordinator, then sum
		// across owners for queue metrics. These count offered work, including
		// failed calls, rather than claiming physical transactions or new rows.
		coordinator := sources[0].Store
		coordinator.projectionReceiverCalls.Add(1)
		coordinator.projectionOfferedRows.Add(int64(rows))
		coordinator.projectionOfferedEvents.Add(int64(events))
		if events == 0 {
			coordinator.projectionCursorOnlyCalls.Add(1)
		}
		at := time.Now()
		var positions map[string]int64
		positions, e = receiver.ApplyReportSourcesObserved(ctx, batches, observe)
		if e == nil {
			for _, source := range selected {
				advanceReportPosition(&source.Store.projectionReceivedSequence, uint64(positions[source.Source]))
			}
		}
		stages[3] += time.Since(at)
		sources[0].Store.projectionWriteNS.Add(stages[3].Nanoseconds())
	} else {
		// The read checkpoints are already durable. An unchanged prefix needs no
		// writer turn; physical retirement can use those existing acknowledgments.
		sources[0].Store.projectionNoopPasses.Add(1)
	}
	wg.Wait()
	// A URL can become blocked after its source event commits. The receiver
	// correctly rejects that event, but waiting for workspace-wide cleanup
	// would pin every subsequent report behind it. Reuse the durable receipt-
	// aware cleanup for only the bounded unacknowledged heads selected here.
	if errors.Is(e, protection.ErrChanged) {
		started := time.Now()
		recovered := true
		for _, source := range selected {
			policy := source.Store.policy
			if !policy.HasDestinationBlocks() {
				continue
			}
			_, match, err := policy.DestinationPayloadFilter()
			if err == nil {
				backend := &SpinePageBackend{Store: source.Store}
				_, _, _, err = backend.CleanupMetadata(ctx, uint64(applied[source.Source]), match, true)
			}
			if err != nil {
				e = errors.Join(e, err)
				recovered = false
				break
			}
		}
		if recovered {
			e = nil
		} // Cleanup committed; retry the durable prefix normally.
		if observe != nil {
			observe("frontier_projection_protection_cleanup", time.Since(started))
		}
	}
	close(done)
	var debt uint64
	for r := range done {
		debt += r.debt
		stages[4] = max(stages[4], r.elapsed)
		e = errors.Join(e, r.err)
	}
	sources[0].Store.projectionRetireNS.Add(stages[4].Nanoseconds())
	// Sources postponed by the whole-pass budget still count toward debt.
	for _, source := range sources {
		found := false
		for _, s := range selected {
			found = found || s.Store == source.Store && s.Source == source.Source
		}
		if !found {
			at, err := source.Store.ReportRetirementCursor(ctx)
			if err != nil {
				return debt, err
			}
			debt += source.Store.view.Load().Next - 1 - at
		}
	}
	return debt, e
}
