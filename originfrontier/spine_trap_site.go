package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Site exclusions are per crawl and keep pending URLs intact. Family owners
// produce assessments; only the canonical-site owner applies its local override.
func (s *SpineStore) ApplyTrapSiteDecision(ctx context.Context, decision frontier.TrapDecision) (bool, error) {
	return s.applyTrapSiteDecision(ctx, decision, false)
}

// ImportLegacyTrapDecision preserves a stored decision during owner-controlled
// migration. It does not fabricate a new classifier assessment.
func (s *SpineStore) ImportLegacyTrapDecision(ctx context.Context, decision frontier.TrapDecision) (bool, error) {
	if decision.Reason != "repeated_structure_and_discovery_with_low_novelty" && decision.Reason != "duplicate_gateway_structure_and_destination" {
		return false, errors.New("unsupported legacy trap decision")
	}
	return s.applyTrapSiteDecision(ctx, decision, true)
}
func (s *SpineStore) applyTrapSiteDecision(ctx context.Context, decision frontier.TrapDecision, legacy bool) (bool, error) {
	clean, refs, err := report.PrepareTrapUpdates(s.policy, []report.TrapUpdate{{Site: decision.Site, Decision: &decision}})
	if err != nil {
		return false, err
	}
	if len(clean) != 1 || clean[0].Decision == nil {
		return false, protection.ErrBlocked
	}
	decision = *clean[0].Decision
	if decision.Site == "" || site.Key(site.HTTPURL(decision.Site)) != decision.Site || !s.buckets[readyBucket(decision.Site, 4096)] {
		return false, ErrFenced
	}
	if err := decision.Settings.Validate(); err != nil {
		return false, err
	}
	if !legacy {
		eligible := decision.Reason == "repeated_structure_and_discovery_with_low_novelty" && decision.Sites >= 3 && decision.Samples >= 2*decision.Settings.MinimumSamples
		if decision.Reason == "duplicate_gateway_structure_and_destination" && decision.Gateway != nil {
			g := decision.Gateway
			eligible = g.Destination != "" && g.Members > frontier.GatewayRepresentativeLimit && len(g.Representatives) == frontier.GatewayRepresentativeLimit
			for _, member := range g.Representatives {
				if member == decision.Site {
					eligible = false
				}
			}
		}
		if !decision.Settings.Enabled || !decision.Settings.Automatic || decision.Family == "" || !eligible {
			return false, errors.New("eligible trap assessment required")
		}
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return false, err
	}
	if len(raw) > 32<<10 {
		return false, errors.New("trap decision exceeds metadata budget")
	}
	fence := s.policy.WriteFence()
	blocked := false
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if err := fence(); err != nil {
				return err
			}
			return commit()
		})
	}, apply: func(view *spineView, batch *pebble.Batch) error {

		allow, err := s.preparedURLValue(view, spineEvidenceKey([]byte("trap/allow/"+decision.Site)))
		if err != nil {
			return err
		}
		if len(allow) > 0 {
			return errSpineAlreadyCommitted
		}
		if err := s.validateRepeatedOwnerVersion(ctx, view); err != nil {
			return err
		}
		key := spineEvidenceKey([]byte("trap/blocked/" + decision.Site))
		current, err := s.preparedURLValue(view, key)
		if err != nil {
			return err
		}
		blocked = true
		if bytes.Equal(current, raw) {
			return errSpineAlreadyCommitted
		}
		if len(current) > 0 {
			var previous frontier.TrapDecision
			if err := json.Unmarshal(current, &previous); err != nil {
				return err
			}
			if !previous.At.Before(decision.At) {
				return errSpineAlreadyCommitted
			}
		}
		if err := preparedURLSet(view, batch, key, raw); err != nil {
			return err
		}
		return s.appendTrapReport(view, batch, report.TrapUpdate{Site: decision.Site, Decision: &decision})
	}}).err
	return blocked, err
}
func (q *PagedQueue) ApplyTrapSiteDecision(ctx context.Context, decision frontier.TrapDecision) (bool, error) {
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return false, errors.New("durable trap site ownership required")
	}
	if q.pageClosing.Load() {
		return false, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return false, err
	}
	blocked, err := sources[q.options.Layout.Owner(decision.Site)].Store.ApplyTrapSiteDecision(ctx, decision)
	if err == nil {
		q.signalAnalysisReport(ctx)
	}
	return blocked, err
}
func (q *PagedQueue) TrapSiteBlocked(ctx context.Context, uri string) (bool, error) {
	canonical := site.Key(uri)
	if canonical == "" {
		return false, errors.New("valid trap destination required")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return false, err
	}
	s := sources[q.options.Layout.Owner(canonical)].Store
	view, err := s.acquireSpineView(true)
	if err != nil {
		return false, err
	}
	defer view.reader.release()
	blocked, err := s.trapSiteBlockedAt(view, canonical)
	if err == nil {
		err = ctx.Err()
	}
	return blocked, err
}

func (s *SpineStore) trapSiteBlockedAt(view *spineView, canonical string) (bool, error) {
	allow, err := s.preparedURLValue(view, spineEvidenceKey([]byte("trap/allow/"+canonical)))
	if err != nil {
		return false, err
	}
	if len(allow) > 0 {
		return false, nil
	}
	blocked, err := s.preparedURLValue(view, spineEvidenceKey([]byte("trap/blocked/"+canonical)))
	if err != nil {
		return false, err
	}
	return len(blocked) > 0, nil
}

// ImportLegacyTrapDecisions is used only by the serialized migration owner.
// Stored assessments retain their original measurements and timestamps.
func (q *PagedQueue) ImportLegacyTrapDecisions(ctx context.Context, decisions []frontier.TrapDecision) error {
	if len(decisions) > 128 {
		return errors.New("bounded legacy trap import required")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return err
	}
	for _, decision := range decisions {
		if err = q.options.Policy.Check(site.HTTPURL(decision.Site)); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return err
		}
		if _, err = sources[q.options.Layout.Owner(decision.Site)].Store.ImportLegacyTrapDecision(ctx, decision); err != nil {
			return err
		}
	}
	q.signalReports()
	return nil
}

func (q *PagedQueue) SetTrapAllowed(ctx context.Context, raw string) error {
	canonical := site.Key(raw)
	if canonical == "" {
		return errors.New("site required")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return err
	}
	s := sources[q.options.Layout.Owner(canonical)].Store
	err = s.policy.GuardMany([]string{site.HTTPURL(canonical)}, func() error {
		return s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
			key := spineEvidenceKey([]byte("trap/allow/" + canonical))
			prior, err := s.preparedURLValue(view, key)
			if err != nil {
				return err
			}
			if len(prior) > 0 {
				return errSpineAlreadyCommitted
			}
			if err = preparedURLSet(view, batch, key, []byte("true")); err != nil {
				return err
			}
			if err = preparedURLSet(view, batch, spineEvidenceKey([]byte("trap/blocked/"+canonical)), nil); err != nil {
				return err
			}
			return s.appendTrapReport(view, batch, report.TrapUpdate{Site: canonical})
		}}).err
	})
	if err == nil {
		q.signal()
		q.signalReports()
	}
	return err
}
