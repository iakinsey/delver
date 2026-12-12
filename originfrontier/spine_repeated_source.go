package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

// ApplyRepeatedSourceEvent owns the canonical-site observation window. Its
// source receipt, exact-host routing and report outbox commit together through
// the existing physical shard loop. Family placement has no effect on it.
type RepeatedSourceResult struct {
	State            repetition.SiteState
	Replay, Repeated bool
}

func (s *SpineStore) ApplyRepeatedSourceEvent(ctx context.Context, input codec.RepeatedSourceEvent) (repetition.SiteState, bool, error) {
	result, err := s.applyRepeatedSourceEvent(ctx, input)
	return result.State, result.Replay, err
}

func (s *SpineStore) applyRepeatedSourceEvent(ctx context.Context, input codec.RepeatedSourceEvent) (RepeatedSourceResult, error) {
	request, transition, err := s.prepareRepeatedSourceEvent(ctx, input)
	if err != nil {
		return RepeatedSourceResult{}, err
	}
	if err = s.submit(ctx, request).err; err != nil {
		return RepeatedSourceResult{}, err
	}
	return RepeatedSourceResult{State: transition.State, Replay: transition.Replay, Repeated: transition.AdmissionRepeated}, nil
}

func (s *SpineStore) prepareRepeatedSourceEvent(ctx context.Context, input codec.RepeatedSourceEvent) (spineRequest, *codec.RepeatedSourceTransition, error) {
	if input.Profile.Site == "" || !s.buckets[readyBucket(input.Profile.Site, 4096)] {
		return spineRequest{}, nil, ErrFenced
	}
	if len(input.Identity) > 512 || len(input.Reason) > 128 || len(input.Profile.Structure) > 64 || len(input.Profile.Text) > 128 || len(input.Profile.Destinations) > 4096 || len(input.Profile.URI)+len(input.Profile.RequestedURI)+len(input.Profile.Event)+len(input.Profile.Site) > 1<<20 {
		return spineRequest{}, nil, errors.New("bounded source event required")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return spineRequest{}, nil, err
	}
	if len(raw) > maximumPageEventBytes-(32<<10) {
		return spineRequest{}, nil, errors.New("source event exceeds byte budget")
	}
	var event codec.RepeatedSourceEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return spineRequest{}, nil, err
	}
	for _, uri := range []string{event.Profile.URI, event.Profile.RequestedURI} {
		if uri != "" {
			if err := s.policy.Check(uri); err != nil {
				return spineRequest{}, nil, err
			}
		}
	}
	fence := s.policy.WriteFence()
	var transition codec.RepeatedSourceTransition
	request := spineRequest{
		nativeKey: fmt.Sprintf("repeated-source/%x", sha256.Sum256(raw)), nativeWork: 1, nativeRows: 128,
		commitGuard: func(commit func() error) error {
			return s.policy.GuardMany(transition.References, func() error {
				if err := fence(); err != nil {
					return err
				}
				return commit()
			})
		},
		apply: func(view *spineView, batch *pebble.Batch) error {
			if err := s.validateRepeatedOwnerVersion(ctx, view); err != nil {
				return err
			}
			var err error
			transition, err = codec.PrepareRepeatedSourceEvent(ctx, spineEvidenceReader{store: s, view: view}, event)
			if err != nil {
				return err
			}
			if len(transition.Mutations) == 0 {
				return errSpineAlreadyCommitted
			}
			if len(transition.Mutations) > 128 {
				return errors.New("source event exceeds transaction budget")
			}
			size := 0
			for _, row := range transition.Mutations {
				size += len(row.Key) + len(row.Value)
				if size > maximumPageEventBytes-(32<<10) {
					return errors.New("source event exceeds mutation byte budget")
				}
				value := row.Value
				if row.Delete {
					value = nil
				}
				if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), value); err != nil {
					return err
				}
			}
			identity := sha256.Sum256(raw)
			for start := 0; start < len(transition.Hosts); start += 128 {
				if view.Next == 0 || view.Next >= 1<<56 {
					return errors.New("source report sequence exhausted")
				}
				update := repetition.Update{Epoch: transition.State.Epoch, Revision: int64(view.Next), Hosts: transition.Hosts[start:min(start+128, len(transition.Hosts))]}
				projection := ReportEffect{Sequence: view.Next, Identity: fmt.Sprintf("repeated-source-%x-%d", identity, start/128), Repeated: []repetition.Update{update}}
				encoded, err := json.Marshal(projection)
				if err != nil {
					return err
				}
				size += len(encoded)
				if size > maximumPageEventBytes-(32<<10) {
					return errors.New("source projection exceeds byte budget")
				}
				if err := batch.Set(spineKey('e', view.Next), encoded, nil); err != nil {
					return err
				}
				view.Next++
			}

			// Version16 fences binaries that lack source-owned assignment/priority receipts.
			return s.requirePreparedFormat(view, batch, 16)
		}}
	return request, &transition, nil
}

func (q *PagedQueue) ApplyRepeatedSourceEvent(ctx context.Context, input codec.RepeatedSourceEvent) (repetition.SiteState, bool, error) {
	result, err := q.commitRepeatedSourceEvent(ctx, input)
	return result.State, result.Replay, err
}

func (q *PagedQueue) commitRepeatedSourceEvent(ctx context.Context, input codec.RepeatedSourceEvent) (RepeatedSourceResult, error) {
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return RepeatedSourceResult{}, errors.New("durable source ownership manifest required")
	}
	if q.pageClosing.Load() {
		return RepeatedSourceResult{}, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return RepeatedSourceResult{}, err
	}
	node := q.options.Layout.Owner(input.Profile.Site)
	result, err := sources[node].Store.applyRepeatedSourceEvent(ctx, input)
	if err == nil && !result.Replay {
		q.signalAnalysisReport(ctx)
	}
	return result, err
}
