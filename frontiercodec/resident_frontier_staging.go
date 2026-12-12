package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

type residentRouteIntent struct {
	Version int
	Receipt string
	Bucket  uint16
	Done    [16]byte
}

func residentRouteKey(receipt string) []byte {
	return []byte("resident/route/" + familyHash([]byte(receipt)))
}

var residentRouteCursorKey = []byte("resident/route-cursor")

// Reference binding consults active/cold resident identity before native range
// allocation. Imported URLs keep their original ID when entering a mailbox.
func (s *ResidentFrontier) reference(ctx context.Context, raw string) (IdentityRef, error) {
	ref, err := describeStagedReference(raw)
	if err != nil || raw == "" {
		return ref, err
	}
	owner, actor, err := s.owner(ref.URI)
	if err != nil {
		return ref, err
	}
	// The owner already holds active identity. Discovery routing needs the ID,
	// not a full request payload or a negative cold-directory lookup per link.
	active, err := actor.activeIdentity(ctx, ref.URI)
	if err == nil {
		ref.ID = active.ID
		return ref, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ref, err
	}
	var existing IdentityRef
	err = s.lab.WithReadView(ctx, owner, func(r Reader) error { var e error; existing, _, e = lookupCanonicalIdentity(ctx, r, ref.URI); return e })
	if err != nil {
		return ref, err
	}
	if existing.ID != 0 {
		return existing, nil
	}

	_, current, found, err := s.lookupCurrent(ctx, ref.URI)
	if err != nil {
		return ref, err
	}
	if found {
		ref.ID = current.Record.ID
	}
	return ref, nil
}
func (s *ResidentFrontier) StageDiscovery(ctx context.Context, id string, input []message.FetcherRequest) error {
	if id == "" {
		return errors.New("discovery delivery identity required")
	}
	if err := s.healthError(); err != nil {
		return err
	}
	delivery := sha256.Sum256([]byte(id))
	for start := 0; start < len(input); start += 128 {
		part := input[start:min(start+128, len(input))]
		original, err := json.Marshal(part)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(original)
		var events []StagedEvent
		deliverySite := ""
		references := map[string]IdentityRef{}
		lookup := func(raw string) (IdentityRef, error) {
			if r, ok := references[raw]; ok {
				return r, nil
			}
			r, e := s.reference(ctx, raw)
			if e == nil {
				references[raw] = r
			}
			return r, e
		}
		for position, wire := range part {
			r := wire
			uri, err := frontiermodel.Normalize(r.URI, "")
			if err != nil || r.Depth < 0 || r.Hops < 0 {
				return errors.New("invalid discovery URL or traversal metadata")
			}
			r.URI = uri
			if deliverySite == "" {
				deliverySite = site.Key(r.Origin)
				if deliverySite == "" {
					deliverySite = site.Key(uri)
				}
			}
			if err = s.policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
				continue
			} else if err != nil {
				return err
			}
			if util.URLFileExcluded(uri, s.params.ExcludedExtensions) {
				continue
			}
			for _, source := range []*string{&r.Origin, &r.ScopeRoot} {
				if *source == "" {
					continue
				}
				if err = s.policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
					*source = ""
				} else if err != nil {
					return err
				}
			}
			target, err := lookup(r.URI)
			if err != nil {
				return err
			}
			source, err := lookup(r.Origin)
			if err != nil {
				return err
			}
			scope, err := lookup(r.ScopeRoot)
			if err != nil {
				return err
			}
			r.Origin, r.ScopeRoot = source.URI, scope.URI
			var sourceID int64
			var repeated bool
			if s.detector != nil && r.Origin != "" {
				sourceID, repeated, err = s.detector.EvidenceSource(ctx, r.Origin)
				if err != nil {
					return err
				}
			}
			events = append(events, StagedEvent{Position: uint8(position), Target: target, Source: source, Scope: scope, Request: r, SourceEvidenceID: sourceID, SourceRepeated: repeated})
		}
		receipt := fmt.Sprintf("discovery/%x/%08d", delivery, start)
		_, err = s.lab.stagePreparedChunkRouting(ctx, receipt, deliverySite, events, preparedDiscoveryFence(s.policy), &digest, false, false, true)
		if err != nil {
			return err
		}
		// Replayed legacy chunks may predate routing intents. The receipt was just
		// validated; establish this bounded outbox if unacknowledged input remains.
		owner, err := s.manifest.RouteCanonicalSite(deliverySite)
		if err != nil {
			return err
		}
		if err = s.ensureRoutingIntent(ctx, owner, receipt); err != nil {
			return err
		}
	}
	return nil
}
func (s *ResidentFrontier) ensureRoutingIntent(ctx context.Context, owner Owner, receipt string) error {
	return s.lab.WithURLMutation(owner, func(e Engine) error {
		if _, err := e.Get(ctx, residentRouteKey(receipt)); err == nil {
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		raw, err := e.Get(ctx, stageKey(receipt))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var chunk stagedEnvelope
		if err = json.Unmarshal(raw, &chunk); err != nil {
			return err
		}
		if chunk.Receipt != receipt || chunk.Version != 5 || chunk.DeliveryBucket >= VirtualBuckets {
			return errors.New("invalid routing source envelope")
		}
		intent, _ := json.Marshal(residentRouteIntent{Version: 1, Receipt: receipt, Bucket: chunk.DeliveryBucket})
		return e.Commit(ctx, []Mutation{{Record: Record{residentRouteKey(receipt), intent}}})
	})
}

// routeDiscoveryPart visits one routing intent and transfers at most20 positions
// to one destination owner. It never scans retained source chunks for refill.
// The independent source cursor is a seek position, valid after job deletion.
func (s *ResidentFrontier) routeDiscoveryPart(ctx context.Context, shard int) (int, error) {
	owner := s.manifest.Owners[shard]
	var row Record
	var intent residentRouteIntent
	err := s.lab.WithReadView(ctx, owner, func(r Reader) error {
		after, err := r.Get(ctx, residentRouteCursorKey)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		prefix := []byte("resident/route/")
		if len(after) > 0 && !bytes.HasPrefix(after, prefix) {
			return errors.New("invalid routing cursor")
		}
		rows, err := r.Scan(ctx, prefix, after, 1)
		if err != nil {
			return err
		}
		if len(rows) == 0 && len(after) > 0 {
			rows, err = r.Scan(ctx, prefix, nil, 1)
			if err != nil {
				return err
			}
		}
		if len(rows) == 0 {
			return nil
		}
		row = rows[0]
		return json.Unmarshal(row.Value, &intent)
	})
	if err != nil || len(row.Key) == 0 {
		return 0, err
	}
	if intent.Version != 1 || intent.Bucket >= VirtualBuckets || !bytes.Equal(row.Key, residentRouteKey(intent.Receipt)) {
		return 0, errors.New("invalid discovery routing intent")
	}
	s.lab.manifestMu.Lock()
	mapping := *s.lab.manifestViewLocked()
	s.lab.manifestMu.Unlock()
	if mapping.Owners[mapping.Buckets[intent.Bucket]] != owner {
		return 0, ErrStaleOwner
	}
	events, err := s.lab.LoadStageChunk(ctx, owner, intent.Receipt)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return 0, err
		}
		var exists bool
		check := s.lab.WithReadView(ctx, owner, func(r Reader) error {
			_, e := r.Get(ctx, stageKey(intent.Receipt))
			exists = e == nil
			if e != nil && !errors.Is(e, ErrNotFound) {
				return e
			}
			return nil
		})
		if check != nil {
			return 0, check
		}
		if exists {
			// Preserve the job if a concurrent purge is rewriting a foreign reference.
			if e := s.lab.WithURLMutation(owner, func(e Engine) error {
				return e.Commit(ctx, []Mutation{{Record: Record{residentRouteCursorKey, row.Key}}})
			}); e != nil {
				return 0, e
			}
			return 0, ErrReadChanged
		}
	}
	var selected []StagedEvent
	target := -1
	remaining := 0
	confirmed := 0
	for _, event := range events {
		if intent.Done[event.Position/8]&(1<<(event.Position%8)) != 0 {
			continue
		}
		remaining++
		route, err := mapping.RouteCanonicalSite(event.Target.Site)
		if err != nil {
			return 0, err
		}
		copied, err := s.mailboxes[route.Shard].copiedSourcePosition(ctx, intent.Bucket, intent.Receipt, event)
		if err != nil && !errors.Is(err, protection.ErrChanged) {
			return 0, err
		}
		if err != nil {
			continue
		}
		if copied {
			intent.Done[event.Position/8] |= 1 << (event.Position % 8)
			remaining--
			confirmed++
			continue
		}
		if err = s.policy.Check(event.Target.URI); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return 0, err
		}
		for _, pair := range []struct {
			ref    *IdentityRef
			wire   *string
			source bool
		}{{&event.Source, &event.Request.Origin, true}, {&event.Scope, &event.Request.ScopeRoot, false}} {
			if pair.ref.URI == "" {
				continue
			}
			if err = s.policy.Check(pair.ref.URI); errors.Is(err, protection.ErrBlocked) {
				*pair.ref = IdentityRef{}
				*pair.wire = ""
				if pair.source {
					event.SourceEvidenceID = 0
					event.SourceRepeated = false
				}
			} else if err != nil {
				return 0, err
			}
		}

		if target < 0 {
			target = route.Shard
		}
		if route.Shard == target && len(selected) < 20 {
			selected = append(selected, event)
		}
	}
	copied := 0
	if len(selected) > 0 {
		positions := make([]byte, len(selected))
		for i, e := range selected {
			positions[i] = e.Position
		}
		operation := "route/" + intent.Receipt + "/" + familyHash(positions)
		err = s.mailboxes[target].Copy(ctx, operation, intent.Receipt, intent.Bucket, selected)
		if err == nil {
			copied = len(selected)
			for _, event := range selected {
				intent.Done[event.Position/8] |= 1 << (event.Position % 8)
			}
		} else if !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) {
			return 0, err
		}
	}
	// A policy-deferred job stays queued and the cursor advances to other jobs.
	// Copy can commit before this source progress commit; its position receipts
	// make a crash in between replayable, without creating another variant.
	err = s.lab.WithURLMutation(owner, func(e Engine) error {
		current, err := e.Get(ctx, row.Key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(current, row.Value) {
			return ErrReadChanged
		}
		changes := []Mutation{{Record: Record{residentRouteCursorKey, row.Key}}}
		if remaining == copied {
			changes = append(changes, Mutation{Record: Record{Key: row.Key}, Delete: true})
		} else {
			encoded, _ := json.Marshal(intent)
			changes = append(changes, Mutation{Record: Record{row.Key, encoded}})
		}
		return e.Commit(ctx, changes)
	})
	return copied + confirmed, err
}
