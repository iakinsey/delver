package originfrontier

import (
	"context"
)

type analysisReportBatchKey struct{}

// Native analysis already joins its durable family and destination effects.
// Wake the derived report consumer once at that boundary, including failures;
// scheduling, quarantine/cancellation and durability are not deferred.
func (q *PagedQueue) signalAnalysisReport(ctx context.Context) {
	if deferred, _ := ctx.Value(analysisReportBatchKey{}).(bool); deferred {
		return
	}
	q.signalReports()
}
