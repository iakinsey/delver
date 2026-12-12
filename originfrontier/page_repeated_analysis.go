package originfrontier

import (
	"context"
	"errors"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

type RepeatedPageDecision struct {
	FamilyID string
	Reason   string
	Repeated bool
}

// ObserveRepeatedAnalysis uses the existing bounded fingerprints/normalizer.
// It is an optional native resource operation, not a new worker message. A
// source receipt pins the original publication class across retries, while
// later source-assignment convergence remains independently resumable.
func (q *PagedQueue) ObserveRepeatedAnalysis(ctx context.Context, id string, analysis message.CompositeAnalysis, links []string, settings repetition.Settings) (RepeatedPageDecision, error) {
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_repeated_analysis", time.Since(at))
		}
	}()
	result, source, err := q.prepareRepeatedAnalysis(ctx, id, analysis, links, settings)
	if err != nil || source == nil {
		return result, err
	}
	committed, err := q.commitRepeatedSourceEvent(ctx, *source)
	if err != nil {
		return result, err
	}
	return RepeatedPageDecision{FamilyID: source.FamilyID, Reason: source.Reason, Repeated: committed.Repeated}, nil
}

func (q *PagedQueue) repeatedAnalysisInput(ctx context.Context, id string, analysis message.CompositeAnalysis, links []string, settings repetition.Settings) (RepeatedPageDecision, *codec.RepeatedSourceEvent, error) {
	if q.options.NativeSourceRouting {
		started := time.Now()
		defer func() {
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_repeated_prepare", time.Since(started))
			}
		}()
		return q.prepareRepeatedAnalysis(ctx, id, analysis, links, settings)
	}
	decision, err := q.ObserveRepeatedAnalysis(ctx, id, analysis, links, settings)
	return decision, nil, err
}

func (q *PagedQueue) prepareRepeatedAnalysis(ctx context.Context, id string, analysis message.CompositeAnalysis, links []string, settings repetition.Settings) (RepeatedPageDecision, *codec.RepeatedSourceEvent, error) {
	var result RepeatedPageDecision
	if err := settings.Validate(); err != nil {
		return result, nil, err
	}
	if settings.Mode == "off" {
		result.Reason = "disabled"
		return result, nil, nil
	}
	if id == "" || len(id) > 512 {
		return result, nil, errors.New("bounded analysis delivery identity required")
	}
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return result, nil, errors.New("durable source ownership manifest required")
	}
	if q.pageClosing.Load() {
		return result, nil, ErrClosed
	}
	p, reason := repetition.Build(analysis, links, settings)
	for _, uri := range []string{p.URI, p.RequestedURI} {
		if uri != "" {
			if err := q.options.Policy.Check(uri); err != nil {
				return result, nil, err
			}
		}
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return result, nil, err
	}
	node := q.options.Layout.Owner(p.Site)
	s := sources[node].Store
	view, err := s.acquireSpineView(true)
	if err != nil {
		return result, nil, err
	}
	replay, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: s, view: view}, id, p, settings)
	view.reader.release()
	if err != nil {
		return result, nil, err
	}
	if replay.Found {
		return RepeatedPageDecision{FamilyID: replay.FamilyID, Reason: replay.Reason, Repeated: replay.Repeated}, nil, nil
	}
	source := codec.RepeatedSourceEvent{Identity: id, Profile: p, Reason: reason, Settings: settings}
	if reason == "" {
		match, err := q.MatchRepeatedOwner(ctx, p, settings)
		if err != nil {
			return result, nil, err
		}
		if match.Limited {
			source.Reason = "candidate_limit"
		} else {
			source.FamilyID = match.FamilyID
			if source.FamilyID == "" {
				source.FamilyID = repetition.ProfileFamilyID(p)
			}
			family, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: id, FamilyID: source.FamilyID, Settings: settings, Profile: p, Resolved: match.FamilyID != ""})
			if err != nil {
				return result, nil, err
			}
			source.AdmissionRepeated = settings.Mode == "deprioritize" && family.Confirmed && !family.Exempt
		}
	}
	return result, &source, nil
}
