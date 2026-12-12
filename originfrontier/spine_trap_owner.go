package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	radix "github.com/hashicorp/go-immutable-radix"
	codec "github.com/iakinsey/delver/frontiercodec"
)

func TrapFamilyBucket(id string) int { return readyBucket("trap-family\x00"+id, 4096) }

func (s *SpineStore) ApplyTrapOwnerEvent(ctx context.Context, input codec.TrapOwnerEvent) (codec.TrapOwnerResult, error) {
	var empty codec.TrapOwnerResult
	if !s.buckets[TrapFamilyBucket(input.FamilyID)] {
		return empty, ErrFenced
	}
	if len(input.Identity) > 512 || len(input.Observation.Signature) != 64 || len(input.Observation.Targets) > 128 || len(input.Observation.Patterns) > 128 || len(input.Observation.Destinations) > 128 || len(input.Observation.URI)+len(input.Observation.Site) > 1<<20 {
		return empty, errors.New("bounded trap event required")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return empty, err
	}
	if len(raw) > maximumPageEventBytes-(32<<10) {
		return empty, errors.New("trap event exceeds byte budget")
	}
	var event codec.TrapOwnerEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return empty, err
	}
	if err := s.policy.Check(event.Observation.URI); err != nil {
		return empty, err
	}
	fence := s.policy.WriteFence()
	var transition codec.TrapOwnerTransition
	err = s.submit(ctx, spineRequest{nativeKey: fmt.Sprintf("trap-owner/%x", sha256.Sum256(raw)), nativeWork: 1, nativeRows: 128, committed: func() { s.trapResident.put(transition.Family, transition.Digest) }, commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(transition.References, func() error {
			if err := fence(); err != nil {
				return err
			}
			return commit()
		})
	}, apply: func(view *spineView, batch *pebble.Batch) error {
		if err := s.validateRepeatedOwnerVersion(ctx, view); err != nil {
			return err
		}
		var err error
		cached, ok := s.trapResident.heads[event.FamilyID]
		if view.trapHeads != nil {
			if prepared, exists := view.trapHeads.Get([]byte(event.FamilyID)); exists {
				cached, ok = prepared.(spineTrapHead), true
			}
		}
		if ok {
			transition, err = codec.PrepareTrapOwnerEvent(ctx, spineEvidenceReader{store: s, view: view}, event, &cached.Family, cached.Digest)
		} else {
			transition, err = codec.PrepareTrapOwnerEvent(ctx, spineEvidenceReader{store: s, view: view}, event, nil, "")
		}
		if err != nil {
			return err
		}
		if len(transition.Mutations) == 0 {
			return errSpineAlreadyCommitted
		}
		if err := s.checkCompactFamilyCleanup(view, transition.Mutations); err != nil {
			return err
		}
		size := 0
		for _, row := range transition.Mutations {
			size += len(row.Key) + len(row.Value)
			if size > maximumPageEventBytes-(32<<10) {
				return errors.New("trap mutation exceeds byte budget")
			}
			value := row.Value
			if row.Delete {
				value = nil
			}
			if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), value); err != nil {
				return err
			}
		}
		if view.trapHeads == nil {
			view.trapHeads = radix.New()
		}
		view.trapHeads, _, _ = view.trapHeads.Insert([]byte(event.FamilyID), spineTrapHead{Family: transition.Family, Digest: transition.Digest})

		return s.requirePreparedFormat(view, batch, 17)
	}}).err
	if err != nil {
		return empty, err
	}
	return transition.Result, nil
}

func (q *PagedQueue) ApplyTrapOwnerEvent(ctx context.Context, input codec.TrapOwnerEvent) (codec.TrapOwnerResult, error) {
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return codec.TrapOwnerResult{}, errors.New("durable trap ownership manifest required")
	}
	if q.pageClosing.Load() {
		return codec.TrapOwnerResult{}, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return codec.TrapOwnerResult{}, err
	}
	node := int(q.options.Layout.Owners[TrapFamilyBucket(input.FamilyID)])
	result, err := sources[node].Store.ApplyTrapOwnerEvent(ctx, input)
	if err == nil && !result.Replay {
		q.signalAnalysisReport(ctx)
	}
	return result, err
}
