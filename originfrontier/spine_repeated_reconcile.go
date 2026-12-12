package originfrontier

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

var errRepeatedReconcileSettings = errors.New("reconciliation settings differ from source evidence")

type RepeatedReconcileStep struct {
	Cursor        string
	FamilyID      string
	Done          bool
	Limited       bool
	Replay        bool
	WaitingSource bool
	Changed       bool
}

// One bounded pass shares a single immutable, bounded candidate neighborhood.
// Matching remains independent for every observation, including different text
// and destinations. No cache survives the pass or a policy revision.
type repeatedReconcileMemo struct {
	structure  []uint64
	candidates []repeatedOwnerPrototype
	ready      bool
	fence      func() error
}

func (q *PagedQueue) repeatedReconcileMatch(ctx context.Context, p repetition.Profile, settings repetition.Settings, memo *repeatedReconcileMemo) (RepeatedOwnerMatch, error) {
	return q.matchRepeatedOwner(ctx, p, settings, memo)
}

// ReconcileRepeatedOwnerStep routes at most one retained observation. The
// existing source operation must persist the returned cursor after success;
// losing that acknowledgment only replays the destination's durable receipt.
// It neither aliases families nor deletes evidence, and independently checks
// the selected prototype for every observation. No shard is held across writes
// to another shard. Completion applies to the pinned current source window.
func (q *PagedQueue) ReconcileRepeatedOwnerStep(ctx context.Context, sourceID, after string, settings repetition.Settings) (RepeatedReconcileStep, error) {
	return q.reconcileRepeatedOwnerStep(ctx, sourceID, after, settings, nil)
}

func (q *PagedQueue) reconcileRepeatedOwnerStep(ctx context.Context, sourceID, after string, settings repetition.Settings, memo *repeatedReconcileMemo) (RepeatedReconcileStep, error) {
	result := RepeatedReconcileStep{Cursor: after}
	if err := settings.Validate(); err != nil {
		return result, err
	}
	if settings.Mode == "off" {
		return result, errors.New("repeated-page observation is disabled")
	}
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return result, errors.New("durable family ownership manifest required")
	}
	if q.pageClosing.Load() {
		return result, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return result, err
	}
	node := int(q.options.Layout.Owners[RepeatedFamilyBucket(sourceID)])
	s := sources[node].Store
	view, err := s.acquireSpineView(true)
	if err != nil {
		return result, err
	}
	observation, done, err := codec.NextRepeatedOwnerObservation(ctx, spineEvidenceReader{store: s, view: view}, sourceID, after)
	view.reader.release()
	if err != nil {
		return result, err
	}
	if done {
		result.Done = true
		return result, nil
	}
	for _, uri := range []string{observation.Profile.URI, observation.Profile.RequestedURI} {
		if uri != "" {
			if err := s.policy.Check(uri); err != nil {
				return result, err
			}
		}
	}
	if observation.Epoch != repetition.SettingsEpoch(settings) {
		return result, errRepeatedReconcileSettings
	}
	if observation.Exempt || observation.Imported || observation.Unavailable {
		// Keep imported and unavailable evidence as recorded. Exempt
		// observations also retain their original source assignment.
		result.FamilyID, result.Cursor, result.Replay = sourceID, observation.Reference, true
		return result, nil
	}
	match, err := q.repeatedReconcileMatch(ctx, observation.Profile, settings, memo)
	if err != nil {
		return result, err
	}
	if match.Limited {
		result.Limited = true
		return result, nil
	}
	if match.FamilyID == "" {
		return result, errors.New("source observation has no eligible family")
	}
	result.FamilyID = match.FamilyID
	// A source delivery already selected this family. No transfer is needed and
	// only the live producer owns its initial admission classification. Avoid
	// reading or resubmitting a source receipt for this proven no-op.
	if match.FamilyID == sourceID {
		result.Replay = true
		result.Cursor = observation.Reference
		return result, nil
	}
	// A family observation can commit before the live source operation. Only
	// that source operation chooses the initial publication class. Reconciliation
	// must not race it by creating a default-normal receipt.
	source := sources[q.options.Layout.Owner(observation.Profile.Site)].Store
	sourceView, err := source.acquireSpineView(true)
	if err != nil {
		return result, err
	}
	receipt, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: source, view: sourceView}, observation.Delivery, observation.Profile, settings)
	sourceView.reader.release()
	if err != nil {
		return result, err
	}
	if !receipt.Found {
		result.WaitingSource = true
		q.repeatedWaitSource.Add(1)
		return result, nil
	}

	familyReplay := true
	if match.FamilyID != sourceID {
		_, familyReplay, err = q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: observation.Delivery, FamilyID: match.FamilyID, Settings: settings, Profile: observation.Profile})
		if err != nil {
			return result, err
		}
	}
	_, sourceReplay, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: observation.Delivery, FamilyID: match.FamilyID, Settings: settings, Profile: observation.Profile})
	if err != nil {
		return result, err
	}
	result.Changed = !familyReplay || !sourceReplay
	result.Replay = !result.Changed
	result.Cursor = observation.Reference
	return result, nil
}

// ReconcileRepeatedOwnerPending consumes one durable source-family turn. Fresh
// observations coalesce a later pass without rewinding the active cursor. A
// lost destination acknowledgment replays safely; a concurrent new generation
// leaves the newer job untouched. Limited lookup does not advance coverage.
func (q *PagedQueue) ReconcileRepeatedOwnerPending(ctx context.Context, sourceID string, settings repetition.Settings) (RepeatedReconcileStep, bool, error) {
	var result RepeatedReconcileStep
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return result, false, errors.New("durable family ownership manifest required")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return result, false, err
	}
	node := int(q.options.Layout.Owners[RepeatedFamilyBucket(sourceID)])
	s := sources[node].Store
	view, err := s.acquireSpineView(true)
	if err != nil {
		return result, false, err
	}
	job, err := codec.ReadRepeatedOwnerReconcileJob(ctx, spineEvidenceReader{store: s, view: view}, sourceID)
	view.reader.release()
	if errors.Is(err, codec.ErrNotFound) {
		result.Done = true
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	memo := &repeatedReconcileMemo{fence: q.options.Policy.WriteFence()}
	cursor, processed := job.Cursor, 0
	for step := 0; step < 8; step++ {
		next, e := q.reconcileRepeatedOwnerStep(ctx, sourceID, cursor, settings, memo)
		if errors.Is(e, errRepeatedReconcileSettings) {
			// Retire an obsolete job without reusing its evidence under new
			// thresholds. The generation-checked acknowledgment below keeps a
			// concurrently requested current-epoch pass alive.
			result = next
			result.Cursor, result.Done = cursor, true
			break
		}
		if e != nil {
			return next, false, e
		}
		if next.Limited || next.WaitingSource {
			if processed == 0 {
				return next, false, nil
			}
			break // Commit the completed prefix; leave the unavailable head pending.
		}
		result = next
		if result.Done {
			break
		}
		processed++
		cursor = result.Cursor
		if result.Changed {
			break // A cross-owner durable transfer retains its own bounded turn.
		}
	}
	var acknowledged bool
	err = s.submitCompactCleanup(ctx, func(view *spineView) ([]codec.Mutation, error) {
		rows, ok, e := codec.PrepareRepeatedOwnerReconcileAck(ctx, spineEvidenceReader{store: s, view: view}, sourceID, job, result.Cursor, result.Done)
		if e != nil {
			return nil, e
		}
		marker, e := s.preparedURLValue(view, spineEvidenceKey([]byte(fmt.Sprintf("native/family-cleanup/%x", sha256.Sum256([]byte("repeated/family/"+sourceID))))))
		if e != nil {
			return nil, e
		}
		if len(marker) > 0 {
			return nil, errCompactFamilyCleanupPending
		}
		acknowledged = ok
		if ok && result.Done && len(rows) == 1 && !rows[0].Delete {
			// The active pass finished, but concurrent arrivals left one
			// coalesced pass. Public operation progress is not complete yet.
			result.Done = false
			result.Cursor = ""
		}
		return rows, nil
	})
	if err == nil && acknowledged {
		q.repeatedCompleted.Add(uint64(processed))
	}
	return result, acknowledged, err
}
