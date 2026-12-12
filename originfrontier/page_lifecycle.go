package originfrontier

import (
	"context"
	"math"
	"time"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// The original observation's time/request makes replay deterministic. Missing
// historical timestamps remain unavailable rather than becoming fresh visits.
func (q *PagedQueue) terminalObservation(ctx context.Context, analysis message.CompositeAnalysis, excluded bool) (*TerminalObservation, error) {
	if q.options.Lifecycle == nil {
		return nil, nil
	}
	request := analysis.FetcherRequest
	var err error
	request.URI, _, err = report.Normalize(request.URI)
	if err != nil {
		return nil, err
	}
	put, allowed, err := q.preparePageDiscovery(ctx, request, types.Message{})
	if err != nil || !allowed {
		return nil, err
	}
	unavailable := analysis.Timestamp < 1 || analysis.Timestamp > math.MaxInt64/int64(time.Second) || analysis.ElapsedTimeMs < 0 || analysis.ElapsedTimeMs > math.MaxInt64/int64(time.Millisecond)
	if unavailable {
		q.lifecycleUnavailable.Add(1)
		return &TerminalObservation{OwnerClock: true, Work: put.work, Unavailable: true, Excluded: excluded}, nil
	}
	at := lifecycleQueuedLowerBound(analysis.Timestamp*int64(time.Second), request.QueuedAt)
	if analysis.ElapsedTimeMs > 0 {
		at = lifecycleDeadline(at, time.Duration(analysis.ElapsedTimeMs)*time.Millisecond)
	}
	return &TerminalObservation{OwnerClock: true, Work: put.work, At: at, Excluded: excluded}, nil
}
