package originfrontier

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/types/message"
)

// AnalyzeStoredRepeated uses the same evidence path and delivery identities as
// live processing. It neither fetches a page nor republishes its discoveries.
func (q *PagedQueue) AnalyzeStoredRepeated(ctx context.Context, id string, analysis message.CompositeAnalysis, links []string) error {
	if q.options.RepeatedPages == nil || q.options.RepeatedPages.Mode == "off" {
		return errors.New("repeated-page analysis is off")
	}
	_, err := q.ObserveRepeatedAnalysis(ctx, id, analysis, links, *q.options.RepeatedPages)
	return err
}

// MaintainStoredRepeated performs one ordinary bounded maintenance turn. A
// stalled or limited reconciliation remains pending instead of being presented
// as completed analysis. The workspace operation owns cancellation/checkpoints.
func (q *PagedQueue) MaintainStoredRepeated(ctx context.Context) (bool, error) {
	if _, err := q.ProcessRepeatedMaintenance(ctx); err != nil {
		return false, err
	}
	debt, err := q.ProjectReports(ctx)
	if err != nil {
		return false, err
	}
	if debt != 0 {
		return false, nil
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return false, err
	}
	for _, source := range sources {
		view, err := source.Store.acquireSpineView(true)
		if err != nil {
			return false, err
		}
		rows, err := (spineEvidenceReader{store: source.Store, view: view}).Scan(ctx, []byte("native/repeated-event-reconcile/"), nil, 1)
		view.reader.release()
		if err != nil {
			return false, err
		}
		if len(rows) != 0 {
			return false, nil
		}
	}
	return true, ctx.Err()
}

// AnalyzeStoredTraps reuses live derived inputs without fetching or discovery.
func (q *PagedQueue) AnalyzeStoredTraps(ctx context.Context, id string, c message.CompositeAnalysis, links []string) error {
	if c.Timestamp <= 0 {
		return errors.New("stored trap observation timestamp unavailable")
	}
	if q.options.Traps == nil || !q.options.Traps.Enabled {
		return errors.New("trap analysis is off")
	}
	if _, err := q.ObserveTrapAnalysis(ctx, id, c, *q.options.Traps); err != nil {
		return err
	}
	_, err := q.observeGatewayAnalysis(ctx, id, c, *q.options.Traps)
	return err
}
func (q *PagedQueue) MaintainStoredTraps(ctx context.Context) (bool, error) {
	worked, err := q.ProcessTrapMaintenance(ctx)
	if err != nil {
		return false, err
	}
	debt, err := q.ProjectReports(ctx)
	return !worked && debt == 0, err
}
