package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

// SetRepeatedOwnerExemption commits only the family-owned administrative change
// and its report effect. Callers must separately finish pending-work routing
// before reporting the workspace operation complete.
func (s *SpineStore) SetRepeatedOwnerExemption(ctx context.Context, id string, exempt bool) (repetition.FamilyState, bool, error) {
	return s.setRepeatedOwnerExemption(ctx, id, exempt, "")
}
func (s *SpineStore) setRepeatedOwnerExemption(ctx context.Context, id string, exempt bool, reportEpoch string) (repetition.FamilyState, bool, error) {
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != 32 {
		return repetition.FamilyState{}, false, errors.New("family fingerprint identity required")
	}
	if !s.buckets[RepeatedFamilyBucket(id)] {
		return repetition.FamilyState{}, false, ErrFenced
	}
	fence := s.policy.WriteFence()
	var change codec.RepeatedOwnerTransition
	err = s.submit(ctx, spineRequest{
		nativeKey: fmt.Sprintf("repeated-exemption/%s/%t/%s", id, exempt, reportEpoch), nativeWork: 1, nativeRows: 128,
		commitGuard: func(commit func() error) error {
			return s.policy.GuardMany(change.References, func() error {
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
			change, err = codec.PrepareRepeatedOwnerExemption(ctx, spineEvidenceReader{store: s, view: view}, id, exempt)
			if err != nil {
				return err
			}
			if err := s.checkCompactFamilyCleanup(view, change.Mutations); err != nil {
				return err
			}
			if len(change.Mutations) == 0 {
				return errSpineAlreadyCommitted
			}
			size := 0
			for _, row := range change.Mutations {
				size += len(row.Key) + len(row.Value)
				value := row.Value
				if row.Delete {
					value = nil
				}
				if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), value); err != nil {
					return err
				}
			}
			if view.Next == 0 || view.Next >= 1<<56 {
				return errors.New("family override report sequence exhausted")
			}
			if !exempt && (reportEpoch == "" || change.State.Epoch == reportEpoch) {
				if len(change.Mutations)+1 > 128 {
					return errors.New("family override reconciliation exceeds transaction budget")
				}
				generation := sha256.Sum256([]byte(fmt.Sprintf("administrative/%s/%d", id, view.Next)))
				job, err := json.Marshal(codec.RepeatedOwnerReconcileJob{Generation: fmt.Sprintf("%x", generation)})
				if err != nil {
					return err
				}
				if err := preparedURLSet(view, batch, spineEvidenceKey([]byte("native/repeated-event-reconcile/"+id)), job); err != nil {
					return err
				}
			}
			epoch := reportEpoch
			if epoch == "" {
				epoch = change.State.Epoch
			}
			update := repetition.Update{Epoch: epoch, Revision: int64(view.Next), Families: []repetition.Family{change.State.Family}}
			effect := ReportEffect{Sequence: view.Next, Identity: fmt.Sprintf("repeated-exemption-%s-%d", id, view.Next), Repeated: []repetition.Update{update}}
			encoded, err := json.Marshal(effect)
			if err != nil {
				return err
			}
			if size+len(encoded) > maximumPageEventBytes-(32<<10) {
				return errors.New("family override exceeds byte budget")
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
	return change.State, change.Replay, nil
}

func (q *PagedQueue) SetRepeatedOwnerExemption(ctx context.Context, id string, exempt bool) (repetition.FamilyState, bool, error) {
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
	node := int(q.options.Layout.Owners[RepeatedFamilyBucket(id)])
	settings := repetition.Default()
	if q.options.RepeatedPages != nil {
		settings = *q.options.RepeatedPages
	}
	state, replay, err := sources[node].Store.setRepeatedOwnerExemption(ctx, id, exempt, repetition.SettingsEpoch(settings))
	if err == nil && !replay {
		q.signalAnalysisReport(ctx)
	}
	return state, replay, err
}
