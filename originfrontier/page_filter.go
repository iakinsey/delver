package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

// Active hints remain in the shard owner. A bounded cold lookup prevents an
// empty/rebuilt hint cache from treating visited destinations as new work.
// This runs on discovery, not selection, and never scans retained history.
func (q *PagedQueue) filterPageDiscoveries(ctx context.Context, node int, puts []readyCommand) readyAnswer {
	started := time.Now()
	controller := q.controller.Load()
	defer func() {
		if controller != nil {
			controller.Measure("frontier_discovery_filter", time.Since(started))
		}
	}()
	if q.finiteDedup() {
		for i := range puts {
			puts[i].recheckCompleted = true
		}
	}
	answer := q.owners[node].call(ctx, readyCommand{kind: "filter", puts: puts})
	if controller != nil {
		controller.Measure("frontier_discovery_filter_owner", time.Since(started))
	}
	if answer.err != nil || len(answer.puts) == 0 || !q.nativeURLAccounting.Load() {
		return answer
	}
	historyStarted := time.Now()
	defer func() {
		if controller != nil {
			controller.Measure("frontier_discovery_history", time.Since(historyStarted))
		}
	}()
	if len(answer.puts) > 128 {
		answer.err = errors.New("bounded discovery filter required")
		return answer
	}
	backend, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		answer.err = errors.New("native URL accounting requires native ownership")
		return answer
	}
	view, err := backend.Store.acquireSpineView(true)
	if err != nil {
		answer.err = err
		return answer
	}
	defer view.reader.release()
	workers := 1
	if len(answer.puts) >= 8 {
		workers = 4
	}
	lookupStarted := time.Now()
	lookups := q.lookupNativeHistoryBatch(ctx, view, answer.puts, workers)
	if controller != nil {
		controller.Measure("frontier_discovery_history_lookup", time.Since(lookupStarted))
	}
	kept := make([]readyCommand, 0, len(answer.puts))
	var visits []string
	for i, lookup := range lookups {
		if lookup.err != nil {
			answer.err = lookup.err
			return answer
		}
		if lookup.keep {
			kept = append(kept, answer.puts[i])
		}
		if lookup.visited != "" {
			visits = append(visits, lookup.visited)
		}
	}

	// A historical hit may warm the bounded hint, but the exact classification
	// must not wait behind unrelated durable operations in the ready owner.
	if len(visits) > 0 {
		rememberStarted := time.Now()
		err := q.warmHistoricalVisits(ctx, visits)
		if controller != nil {
			controller.Measure("frontier_discovery_history_remember", time.Since(rememberStarted))
		}
		if err != nil {
			answer.err = err
			return answer
		}
	}
	answer.puts = kept
	return answer
}

// A batch pins one immutable snapshot. Independent cold reads may overlap, but
// every result retains its input position and all readers join before release.
// The fixed bound is internal; worker/queue interfaces and fetch limits do not
// change. Small batches use the ordinary single-reader path.
type nativeHistoryLookup struct {
	keep    bool
	visited string
	err     error
}

func (q *PagedQueue) lookupNativeHistoryBatch(ctx context.Context, view *spineView, puts []readyCommand, workers int) []nativeHistoryLookup {
	out := make([]nativeHistoryLookup, len(puts))
	if len(puts) == 0 {
		return out
	}
	workers = min(max(1, workers), 4, len(puts))
	if workers == 1 {
		scratch, slot := nativeHistoryScratch(view)
		defer releaseNativeHistoryScratch(slot)
		for i, put := range puts {
			out[i] = q.lookupNativeHistoryScratch(ctx, view, put, scratch)
		}
		return out
	}
	var joined sync.WaitGroup
	joined.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func(worker int) {
			defer joined.Done()
			scratch, slot := nativeHistoryScratch(view)
			defer releaseNativeHistoryScratch(slot)
			for i := worker; i < len(puts); i += workers {
				out[i] = q.lookupNativeHistoryScratch(ctx, view, puts[i], scratch)
			}
		}(worker)
	}
	joined.Wait()
	return out
}

func nativeHistoryScratch(view *spineView) ([]byte, *coldReadBuffer) {
	if view != nil && view.cold != nil && !view.cold.disabled.Load() {
		// A fixed, nonblocking set of buffers replaces per-pass allocations.
		// Contention and unusually large buckets use the pinned primary view.
		if slot := view.cold.acquireReadBuffer(); slot != nil {
			return slot.data[:], slot
		}
	}
	return nil, nil
}

func releaseNativeHistoryScratch(slot *coldReadBuffer) {
	if slot != nil {
		clear(slot.data[:])
		slot.busy.Store(false)
	}
}

func (q *PagedQueue) lookupNativeHistory(ctx context.Context, view *spineView, put readyCommand) nativeHistoryLookup {
	scratch, slot := nativeHistoryScratch(view)
	defer releaseNativeHistoryScratch(slot)
	return q.lookupNativeHistoryScratch(ctx, view, put, scratch)
}

func (q *PagedQueue) lookupNativeHistoryScratch(ctx context.Context, view *spineView, put readyCommand, scratch []byte) nativeHistoryLookup {
	if err := ctx.Err(); err != nil {
		return nativeHistoryLookup{err: err}
	}
	// Explicit revisits and improvements to pending work remain eligible.
	if put.explicit || put.persisted {
		return nativeHistoryLookup{keep: true}
	}
	uri, host, err := report.Normalize(put.work.URL)
	if err != nil {
		return nativeHistoryLookup{err: err}
	}
	q.historyLookups.Add(1)
	key := nativeURLKey(uri)
	var receipt nativeURLReceipt
	cached := false
	if c := view.cold; c != nil && len(scratch) > 0 {
		var present bool
		receipt, present, cached = c.receiptWithScratch(key, host, uri, scratch)
		if cached && !present {
			// The builder certifies all-row coverage. Partial or changed-policy
			// snapshots already fall back inside receiptWithScratch.
			q.historyMissing.Add(1)
			return nativeHistoryLookup{keep: true}
		}
	}
	// Compact receipt acceleration omits lifecycle markers. Finite dedup
	// must read the authoritative row before deciding that history suppresses it.
	if cached && (receipt.Responded || receipt.TerminalSeen) && q.finiteDedup() {
		cached = false
	}
	if !cached {
		raw, closeValue, e := view.reader.Get(key)
		if errors.Is(e, pebble.ErrNotFound) {
			q.historyMissing.Add(1)
			return nativeHistoryLookup{keep: true}
		}
		if e != nil {
			return nativeHistoryLookup{err: e}
		}
		err = json.Unmarshal(raw, &receipt)
		closeValue.Close()
	}
	if err == nil && (receipt.Host != host || receipt.URI != "" && receipt.URI != uri) {
		err = errors.New("native URL receipt identity mismatch")
	}
	if err != nil {
		return nativeHistoryLookup{err: err}
	}
	// A hash-only legacy row is insufficient evidence for an exact
	// identity match. Owner-controlled migration hydrates primary URLs.
	if (receipt.Responded || receipt.TerminalSeen) && receipt.URI != "" {
		if q.finiteDedup() && receipt.LifecycleObserved {
			raw, closer, e := view.reader.Get(lifecycleRecordKey(uri))
			if errors.Is(e, pebble.ErrNotFound) {
				active, e := preparedLifecycleActivity(view, uri)
				return nativeHistoryLookup{keep: !active, err: e}
			}
			if e != nil {
				return nativeHistoryLookup{err: e}
			}
			var terminal terminalWorkState
			e = json.Unmarshal(raw, &terminal)
			closer.Close()
			if e != nil {
				return nativeHistoryLookup{err: e}
			}
			if terminal.Version != 1 || terminal.Work.URL != uri {
				return nativeHistoryLookup{err: errors.New("lifecycle history identity mismatch")}
			}
			if terminal.DedupExpired {
				active, e := preparedLifecycleActivity(view, uri)
				return nativeHistoryLookup{keep: !active, err: e}
			}
		}
		q.historyHits.Add(1)
		return nativeHistoryLookup{visited: uri}
	}
	return nativeHistoryLookup{keep: true}
}

func (q *PagedQueue) finiteDedup() bool {
	return q.ReadyQueue != nil && q.options.Lifecycle != nil && q.options.Lifecycle.DedupFor > 0
}
