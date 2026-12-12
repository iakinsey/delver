package originfrontier

import (
	"context"
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
)

var errCombinedSourceBudget = errors.New("combined source analysis exceeds transaction budget")

func setAnalysisPriority(groups []nativeAnalysisGroup, repeated bool) {
	for i := range groups {
		for j := range groups[i].puts {
			groups[i].puts[j].work.Repeated = repeated
		}
	}
}

// Classification and the first publication chunk share an owner and Sync when
// both fit their existing bounds. The source decision is prepared first, so
// routing identities contain exactly the authoritative provenance. Other
// owners, oversized transactions and legacy layouts retain the ordinary path.
func (q *PagedQueue) commitRepeatedRoutedAnalysis(ctx context.Context, id string, sources []SpineReportSource, source int, groups []nativeAnalysisGroup, event codec.RepeatedSourceEvent) error {
	started := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_source_publication", time.Since(started))
		}
	}()
	standalone := func() error {
		decision, err := q.commitRepeatedSourceEvent(ctx, event)
		if err != nil {
			return err
		}
		setAnalysisPriority(groups, decision.Repeated)
		return q.commitRoutedAnalysis(ctx, id, sources, source, groups)
	}
	if q.options.Layout.Owner(event.Profile.Site) != source {
		return standalone()
	}
	s := sources[source].Store
	sourceRequest, transition, err := s.prepareRepeatedSourceEvent(ctx, event)
	if err != nil {
		return err
	}
	// Preserve the existing no-delay grouping opportunities for small pages.
	// Priority changes do not change the work/edge counts of the first chunk.
	probe, _ := sourceRoutingInput(groups, source, sourceRoutingPartsBound(sources, groups, 64, 8), true, 3)
	_, work, rows, err := s.validateRouting(probe.Routing)
	if err != nil {
		return err
	}
	var plan routedAnalysisPlan
	var effectRefs []string
	var sourceChanged, effectChanged bool
	fence := s.policy.WriteFence()
	request := spineRequest{
		nativeKey:  "source-analysis/" + sourceRequest.nativeKey,
		nativeWork: max(1, work),
		nativeRows: min(512, 128+rows+2),
		commitGuard: func(commit func() error) error {
			return sourceRequest.commitGuard(func() error {
				return s.policy.GuardMany(effectRefs, func() error {
					if err := fence(); err != nil {
						return err
					}
					return commit()
				})
			})
		},
		apply: func(view *spineView, batch *pebble.Batch) error {
			err := sourceRequest.apply(view, batch)
			sourceChanged = err == nil
			if err != nil && !errors.Is(err, errSpineAlreadyCommitted) {
				return err
			}
			setAnalysisPriority(groups, transition.AdmissionRepeated)
			plan, err = prepareRoutedAnalysis(ctx, id, sources, source, groups)
			if err != nil {
				return err
			}
			input, err := plan.next(groups, source, q.nativeURLAccounting.Load())
			if err != nil {
				return err
			}
			effect, refs, _, err := s.prepareNativeEffects(input)
			if err != nil {
				return err
			}
			effectRefs = refs
			s.countNativeInput(effect)
			err = effect.apply(view, batch)
			effectChanged = err == nil
			if err != nil && !errors.Is(err, errSpineAlreadyCommitted) {
				return err
			}
			// The owner adds one totals record after preparation.
			if batch.Count() > 127 || len(batch.Repr()) > maximumPageEventBytes-(32<<10) {
				return errCombinedSourceBudget
			}
			if !sourceChanged && !effectChanged {
				return errSpineAlreadyCommitted
			}
			return nil
		},
	}
	err = s.submit(ctx, request).err
	if errors.Is(err, errCombinedSourceBudget) {
		s.sourceAnalysisBudgetFallbacks.Add(1)
		return standalone()
	}
	if err != nil {
		return err
	}
	if sourceChanged && effectChanged {
		s.sourceAnalysisCombined.Add(1)
	}
	if sourceChanged {
		q.signalAnalysisReport(ctx)
	}
	return q.finishRoutedAnalysis(ctx, sources, source, groups, &plan)
}
