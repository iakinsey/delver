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

// Family evidence has its own virtual-bucket namespace. URL/origin/site-budget
// placement remains canonical-site based. The same immutable ownership manifest
// maps both namespaces to physical shards; no global evidence owner is used.
func RepeatedFamilyBucket(id string) int { return readyBucket("repeated-family\x00"+id, 4096) }

var errNativeEventOwnership = errors.New("event-owned evidence requires native processing or reverse projection")

func (s *SpineStore) validateRepeatedOwnerVersion(ctx context.Context, view *spineView) error {
	raw, err := s.preparedURLValue(view, []byte("format"))
	if err != nil {
		return err
	}
	if version, valid := spineFormatVersion(raw); valid && version >= 15 {
		return nil
	}
	rows, err := (spineEvidenceReader{store: s, view: view}).Scan(ctx, nil, nil, 1)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		return codec.ErrRepeatedEventMigration
	}
	return nil
}

// ApplyRepeatedOwnerEvent is the family-owner boundary, not a worker/queue
// interface. It accepts only its assigned family bucket and acknowledges only
// after its replay receipt, frame, observation and indexes commit together.
func (s *SpineStore) ApplyRepeatedOwnerEvent(ctx context.Context, input codec.RepeatedOwnerEvent) (repetition.FamilyState, bool, error) {
	if !s.buckets[RepeatedFamilyBucket(input.FamilyID)] {
		return repetition.FamilyState{}, false, ErrFenced
	}
	if len(input.Profile.Structure) != 64 || len(input.Profile.Text) > 128 || len(input.Profile.Destinations) > 4096 || len(input.Identity) > 512 || len(input.Profile.URI)+len(input.Profile.RequestedURI)+len(input.Profile.Event)+len(input.Profile.Site) > 1<<20 {
		return repetition.FamilyState{}, false, errors.New("bounded repeated owner event required")
	}
	// The mailbox must own its input; caller mutation cannot race preparation.
	raw, err := json.Marshal(input)
	if err != nil {
		return repetition.FamilyState{}, false, err
	}
	if len(raw) > maximumPageEventBytes-(32<<10) {
		return repetition.FamilyState{}, false, errors.New("repeated owner event exceeds byte budget")
	}
	var event codec.RepeatedOwnerEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return repetition.FamilyState{}, false, err
	}
	for _, uri := range []string{event.Profile.URI, event.Profile.RequestedURI} {
		if uri != "" {
			if err := s.policy.Check(uri); err != nil {
				return repetition.FamilyState{}, false, err
			}
		}
	}
	fence := s.policy.WriteFence()
	var transition codec.RepeatedOwnerTransition
	err = s.submit(ctx, spineRequest{
		nativeKey: fmt.Sprintf("repeated-owner/%x", sha256.Sum256(raw)), nativeWork: 1, nativeRows: 128,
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
			transition, err = codec.PrepareRepeatedOwnerEvent(ctx, spineEvidenceReader{store: s, view: view}, event)
			if err != nil {
				return err
			}
			if err := s.checkCompactFamilyCleanup(view, transition.Mutations); err != nil {
				return err
			}
			if len(transition.Mutations) == 0 {
				return errSpineAlreadyCommitted
			}
			size := 0
			for _, row := range transition.Mutations {
				size += len(row.Key) + len(row.Value)
				if size > maximumPageEventBytes-(32<<10) {
					return errors.New("repeated owner mutation exceeds byte budget")
				}
				value := row.Value
				if row.Delete {
					value = nil
				}
				if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), value); err != nil {
					return err
				}
			}
			if view.Next == 0 || view.Next >= 1<<56 {
				return errors.New("repeated owner report sequence exhausted")
			}
			update := repetition.Update{Epoch: transition.State.Epoch, Revision: int64(view.Next), Families: []repetition.Family{transition.State.Family}}
			identity := sha256.Sum256(raw)
			projection := ReportEffect{Sequence: view.Next, Identity: fmt.Sprintf("repeated-owner-%x", identity), Repeated: []repetition.Update{update}}
			encoded, err := json.Marshal(projection)
			if err != nil {
				return err
			}
			if size+len(encoded) > maximumPageEventBytes-(32<<10) {
				return errors.New("repeated owner projection exceeds byte budget")
			}
			if err := batch.Set(spineKey('e', view.Next), encoded, nil); err != nil {
				return err
			}
			view.Next++
			return s.requirePreparedFormat(view, batch, 18)
		},
	}).err
	if err != nil {
		return repetition.FamilyState{}, false, err
	}
	return transition.State, transition.Replay, nil
}

func (s *SpineStore) CollectRepeatedOwner(ctx context.Context, familyID string) (int, bool, error) {
	if !s.buckets[RepeatedFamilyBucket(familyID)] {
		return 0, false, ErrFenced
	}
	var scanned int
	var done bool
	err := s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
		if err := s.validateRepeatedOwnerVersion(ctx, view); err != nil {
			return nil, err
		}
		rows, n, complete, err := codec.PrepareRepeatedOwnerCollection(ctx, spineEvidenceReader{store: s, view: view}, familyID)
		if err != nil {
			return nil, err
		}
		scanned, done = n, complete
		if err := s.checkCompactFamilyCleanup(view, rows); err != nil {
			return nil, err
		}
		return rows, nil
	})
	if err != nil {
		return 0, false, err
	}
	return scanned, done, nil
}

// Route through the existing queue resource and immutable ownership manifest.
// This is optional native wiring, not another interface required of workers or
// custom queues. The discovery consumer is not activated by this method alone.
func (q *PagedQueue) ApplyRepeatedOwnerEvent(ctx context.Context, input codec.RepeatedOwnerEvent) (repetition.FamilyState, bool, error) {
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return repetition.FamilyState{}, false, errors.New("durable family ownership manifest required")
	}
	if q.pageClosing.Load() {
		return repetition.FamilyState{}, false, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return repetition.FamilyState{}, false, err
	}
	node := int(q.options.Layout.Owners[RepeatedFamilyBucket(input.FamilyID)])
	state, replay, err := sources[node].Store.ApplyRepeatedOwnerEvent(ctx, input)
	if err == nil && !replay {
		q.signalAnalysisReport(ctx)
	}
	return state, replay, err
}
