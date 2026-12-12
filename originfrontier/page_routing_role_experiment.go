package originfrontier

import (
	"context"
	"errors"
)

// The native job role uses the existing worker lifecycle, not a background loop.
func (q *PagedQueue) EnableDedicatedRouting() error {
	if !q.options.NativeSourceRouting || q.reportReceiver.Load() == nil || q.routingWake == nil {
		return errors.New("native routing requires bound source routing")
	}
	q.routingDedicated.Store(true)
	q.signalRouting()
	return nil
}
func (q *PagedQueue) RoutingWakeup() <-chan struct{} { return q.routingWake }
func (q *PagedQueue) signalRouting() {
	if !q.routingDedicated.Load() {
		return
	}
	pending := q.routingDebt() > 0
	for node := range q.routingContinuations {
		pending = pending || q.routingContinuations[node].Load() != nil
	}
	if !pending {
		return
	}
	for range q.backends {
		select {
		case q.routingWake <- struct{}{}:
		default:
		}
	}
}
func (q *PagedQueue) RouteDiscoveries(ctx context.Context) (uint64, error) {
	if q.pageClosing.Load() {
		return 0, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !q.routingDedicated.Load() {
		return 0, errors.New("dedicated routing is not enabled")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return 0, err
	}
	return q.routeDiscoveryPassMode(ctx, sources, true, true)
}
