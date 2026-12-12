package originfrontier

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/protection"
	"time"
)

// PeriodicRevisitsEnabled lets the existing maintenance worker service a
// scheduled crawl on each timer delivery instead of dividing its poll cadence
// by both the maintenance-role count and physical-shard count.
func (q *PagedQueue) PeriodicRevisitsEnabled() bool {
	return q.options.Lifecycle != nil && q.options.Lifecycle.RevisitAfter > 0
}

// Existing maintenance deliveries rotate through shard-local obligations.
// Reconciliation and expiry are bounded independently of retained URL history;
// ordinary selection never waits for the complete reconciliation.
func (q *PagedQueue) ProcessLifecycleMaintenance(ctx context.Context) (worked bool, err error) {
	turn := q.completionMaintenanceTurn.Add(1) - 1
	if turn%8 == 0 && len(q.backends) > 0 && !q.pageClosing.Load() {
		node := int(turn / 8 % uint64(len(q.backends)))
		if native, ok := q.backends[node].(*SpinePageBackend); ok {
			var after []byte
			if prior := q.completionMaintenanceAfter[node].Load(); prior != nil {
				after = []byte(*prior)
			}
			next, n, e := native.Store.retireAnalysisCompletions(ctx, after, time.Now())
			if e != nil {
				return false, e
			}
			cursor := string(next)
			q.completionMaintenanceAfter[node].Store(&cursor)
			q.completionMaintenancePending[node].Store(len(next) > 0)
			if n > 0 {
				return true, nil
			}
		}
	}
	return q.processLifecycleMaintenanceAt(ctx, time.Now())
}

func (q *PagedQueue) processLifecycleMaintenanceAt(ctx context.Context, now time.Time) (worked bool, err error) {
	if q.options.Lifecycle == nil && q.options.Retry == nil {
		return false, nil
	}
	if q.pageClosing.Load() {
		return false, ErrClosed
	}
	if len(q.backends) == 0 {
		return false, errors.New("native lifecycle owners unavailable")
	}
	node := int((q.lifecycleTurn.Add(1) - 1) % uint64(len(q.backends)))
	backend, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		return false, errors.New("native lifecycle requires durable owners")
	}
	q.lifecyclePending[node].Store(false)
	continuation := false
	defer func() {
		if err == nil && continuation {
			q.lifecyclePending[node].Store(true)
			q.signalReports()
		}
	}()
	start := time.Now()
	defer func() {
		if worked {
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_lifecycle_maintenance", time.Since(start))
			}
		}
	}()
	if q.options.Retry != nil {
		removed, e := backend.Store.ExpireHTTPOrigins(ctx, now, 32)
		if e != nil {
			return false, e
		}
		if removed > 0 {
			return true, nil
		}
	}
	if q.options.Lifecycle == nil {
		return false, nil
	}
	scanned, done, err := backend.Store.ReconcileLifecycleActivity(ctx, 32)
	if err != nil {
		return false, err
	}
	if scanned > 0 {
		continuation = true
		return true, nil
	}
	if !done {
		return false, nil
	}
	retired, err := backend.Store.RetireLifecycleActivityProofs(ctx)
	if err != nil {
		return false, err
	}
	if retired > 0 {
		continuation = true
		return true, nil
	}
	scanned, done, err = backend.Store.ReconcileLifecyclePolicy(ctx, 32)
	if err != nil {
		return false, err
	}
	if scanned > 0 {
		continuation = true
		return true, nil
	}
	if !done {
		return false, nil
	}
	revisitCapacity := uint64(0)
	if q.options.Lifecycle.RevisitAfter > 0 {
		for _, owner := range q.backends {
			native, ok := owner.(*SpinePageBackend)
			if !ok {
				return false, errors.New("revisit capacity requires native owners")
			}
			revisitCapacity += native.Store.view.Load().Pending
		}
	}
	// Alternate within each owner. A global parity counter combined with an
	// even shard count would permanently skip the same owners on every round.
	if q.options.Lifecycle.RevisitAfter > 0 && revisitCapacity < uint64(q.options.MaxPending) && q.lifecycleRevisitTurn[node].Add(1)%2 == 1 {
		after := ""
		if cursor := q.lifecycleRevisitAfter[node].Load(); cursor != nil {
			after = *cursor
		}
		rows, e := backend.Store.terminalMaintenanceAfter(ctx, 'r', now, 16, after)
		if e != nil {
			return false, e
		}
		for i, row := range rows {
			cursor := string(lifecycleIndexKey('r', row.RevisitAt, row.Work.URL))
			q.lifecycleRevisitAfter[node].Store(&cursor)
			scheduled, e := backend.Store.ScheduleTerminalRevisit(ctx, row, now)
			if errors.Is(e, protection.ErrBlocked) {
				continue
			}
			if e != nil {
				return false, e
			}
			if scheduled {
				continuation = true
				q.signal()
				if i == len(rows)-1 && len(rows) < 16 {
					q.lifecycleRevisitAfter[node].Store(nil)
				}
				return true, nil
			}
		}
		if len(rows) < 16 {
			q.lifecycleRevisitAfter[node].Store(nil)
		} else {
			continuation = true
		}
	}
	interval, budget := q.options.Lifecycle.cleanupSettings()
	if q.lifecycleCleanupRemaining.Load() == 0 {
		if now.UnixNano() < q.lifecycleNextCleanup.Load() {
			return false, nil
		}
		q.lifecycleCleanupRemaining.Store(int64(budget))
		q.lifecycleCleanupEmpty.Store(0)
		q.lifecycleNextCleanup.Store(lifecycleDeadline(now.UnixNano(), interval))
	}
	remaining := int(q.lifecycleCleanupRemaining.Load())
	var expiry []terminalExpiry
	more := false
	kinds := []byte{'d', 'u'}
	if q.lifecycleExpiryTurn[node].Add(1)%2 == 0 {
		kinds[0], kinds[1] = kinds[1], kinds[0]
	}
	for _, kind := range kinds {
		limit := min(16, remaining-len(expiry))
		if limit < 1 {
			more = true
			break
		}
		rows, e := backend.Store.TerminalMaintenance(ctx, kind, now, limit)
		if e != nil {
			return false, e
		}
		if len(rows) == limit {
			more = true
		}
		for _, row := range rows {
			expiry = append(expiry, terminalExpiry{Kind: kind, Expected: row})
		}
	}
	if len(expiry) == 0 {
		q.markLifecycleCleanupEmpty(node)
		if q.lifecycleCleanupEmpty.Load() == uint32(1<<len(q.backends))-1 {
			q.lifecycleCleanupRemaining.Store(0)
		} else {
			continuation = true
		}
		return false, nil
	}
	if e := backend.Store.ExpireTerminals(ctx, expiry, now); e != nil {
		return false, e
	}
	left := q.lifecycleCleanupRemaining.Add(-int64(len(expiry)))
	if !more {
		q.markLifecycleCleanupEmpty(node)
		if q.lifecycleCleanupEmpty.Load() == uint32(1<<len(q.backends))-1 {
			q.lifecycleCleanupRemaining.Store(0)
			left = 0
		}
	}
	continuation = left > 0
	return true, nil
}

// Continuations use the existing report worker wakeup. They remain pending
// across its other bounded turns, rather than waiting seconds per migration page.
func (q *PagedQueue) LifecycleMaintenancePending() bool {
	for i := range q.lifecyclePending {
		if q.lifecyclePending[i].Load() || q.completionMaintenancePending[i].Load() {
			return true
		}
	}
	return false
}
func (q *PagedQueue) WakeLifecycleMaintenance() {
	if q.LifecycleMaintenancePending() {
		q.signalReports()
	}
}

func (q *PagedQueue) markLifecycleCleanupEmpty(node int) {
	for {
		old := q.lifecycleCleanupEmpty.Load()
		if q.lifecycleCleanupEmpty.CompareAndSwap(old, old|uint32(1<<node)) {
			return
		}
	}
}
