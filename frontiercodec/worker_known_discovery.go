package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func (l *Lab) EnableKnownDiscoveryCompletion() error {
	if !l.concurrentEvidence.Load() || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("known discovery completion requires exclusive concurrent-evidence startup")
	}
	l.finishKnownDiscoveries.Store(true)
	return nil
}

// This read is only a hint. Completion still uses the unchanged admission
// path, which checks current URL state, provenance, protection and capacity at
// the authoritative commit. Reference-only identities cannot skip staging.
func (s *WorkerStore) knownDiscoveryCoalescible(ctx context.Context, ref IdentityRef, request message.FetcherRequest) (bool, error) {
	owner, err := s.lab.routeCapturedSite(ref.Site)
	if err != nil {
		return false, err
	}
	known := false
	err = s.lab.WithReadView(ctx, owner, func(r Reader) error {
		pending, err := LoadPending(ctx, r, ref.ID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if pending.URI != ref.URI {
			return errors.New("known discovery identity changed")
		}
		candidate, err := CandidateFromPending(pending)
		if err != nil {
			return err
		}
		known = frontiermodel.CoalescibleDiscovery(candidate.Candidate, request, s.exclusionPolicy())
		return nil
	})
	return known, err
}

// Complete eligible known discoveries before publishing the chunk receipt.
// Unknown URLs and better traversal paths remain on the original staged path.
// A crash after admission and before the receipt replays ordinary idempotent
// admission; no upstream acknowledgment precedes synchronous durability.
func (s *WorkerStore) finishKnownDiscoveryChunk(ctx context.Context, receipt, deliverySite string, events []StagedEvent, known []bool, fence func([]message.FetcherRequest, func() error) error, upstream *[32]byte) error {
	if upstream == nil || len(known) != len(events) || len(events) > 128 {
		return errors.New("bounded known discovery chunk required")
	}
	unlock := s.lab.lockOperation(receipt)
	defer unlock()
	// Validate the complete original input before performing effects on replay.
	// Search every physical owner so a changed source cannot move a receipt.
	coordinator, err := s.lab.routeCapturedSite(deliverySite)
	if err != nil {
		return err
	}
	h := sha256.New()
	h.Write([]byte("stage-upstream/v1\x00"))
	h.Write([]byte(deliverySite))
	h.Write([]byte{0})
	h.Write(upstream[:])
	digest := h.Sum(nil)
	replayed := false
	for _, owner := range s.owners() {
		err = s.lab.WithReadView(ctx, owner, func(r Reader) error {
			old, err := r.Get(ctx, stageReceiptKey(receipt))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if owner != coordinator || !bytes.Equal(old, digest) {
				return errors.New("staged replay changed complete input or ownership")
			}
			replayed = true
			return nil
		})
		if err != nil {
			return err
		}
	}
	if replayed {
		return nil
	}
	// Staging also owns source/scope identities, even when the destination
	// already exists. Keep those durable relationships before completing an
	// event; redirected sources need not have their own fetched URL record.
	var missing []IdentityRef
	seen := map[string]bool{}
	var guarded []message.FetcherRequest
	for i, event := range events {
		if !known[i] {
			continue
		}
		guarded = append(guarded, event.Request)
		for _, ref := range []IdentityRef{event.Source, event.Scope} {
			if ref.URI != "" && ref.ID == 0 && !seen[ref.URI] {
				seen[ref.URI] = true
				missing = append(missing, ref)
			}
		}
	}
	for start := 0; start < len(missing); start += 128 {
		part := missing[start:min(start+128, len(missing))]
		if err = fence(guarded, func() error { _, err := s.lab.InternReferences(ctx, part); return err }); err != nil {
			return err
		}
	}
	var requests []message.FetcherRequest
	var positions []int
	for i, event := range events {
		if known[i] {
			requests = append(requests, event.Request)
			positions = append(positions, i)
		}
	}
	results := s.AdmitBatch(ctx, requests)
	completed := make([]bool, len(events))
	for i, err := range results {
		if err == nil {
			completed[positions[i]] = true
			continue
		}
		// These decisions remain durable staged work, exactly as before. A late
		// restricted-URL change is rechecked by the existing staging write fence.
		if errors.Is(err, frontier.ErrCapacity) || errors.Is(err, frontier.ErrTrapExcluded) || errors.Is(err, protection.ErrBlocked) {
			continue
		}
		return err
	}
	remaining := make([]StagedEvent, 0, len(events))
	for i, event := range events {
		if !completed[i] {
			remaining = append(remaining, event)
		}
	}
	_, err = s.lab.stageChunkOwned(ctx, receipt, deliverySite, remaining, fence, upstream, true)
	return err
}
