package originfrontier

import (
	"context"
	"time"
)

type nativeProjectionActivityKey struct{}

type nativeProjectionBudgetKey struct{}
type nativeProjectionBudget struct{ exhausted bool }

// ProjectReportsBulk retains the same bounded pass and synchronous receiver.
// The ordinary maintenance worker may drain another already-full prefix now;
// partial prefixes remain on its existing configured polling cadence.
func (q *PagedQueue) ProjectReportsBulk(ctx context.Context) (uint64, bool, error) {
	budget := &nativeProjectionBudget{}
	debt, err := q.ProjectReports(context.WithValue(ctx, nativeProjectionBudgetKey{}, budget))
	return debt, budget.exhausted, err
}

func markNativeProjectionBudget(ctx context.Context) {
	if budget, _ := ctx.Value(nativeProjectionBudgetKey{}).(*nativeProjectionBudget); budget != nil {
		budget.exhausted = true
	}
}

func markNativeProjectionActive(ctx context.Context) {
	if active, _ := ctx.Value(nativeProjectionActivityKey{}).(*bool); active != nil {
		*active = true
	}
}

// Keep a nonempty-pass distribution as well as the existing all-pass timer.
// Busy ownership checks and empty polls must not dilute maintenance tails.
func (q *PagedQueue) observeReportPass(ctx context.Context) (context.Context, func()) {
	started, active := time.Now(), false
	return context.WithValue(ctx, nativeProjectionActivityKey{}, &active), func() {
		if active {
			if controller := q.controller.Load(); controller != nil {
				controller.Measure("frontier_report_projection_active", time.Since(started))
			}
		}
	}
}
