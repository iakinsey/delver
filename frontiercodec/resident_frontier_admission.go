package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

func (s *ResidentFrontier) exclusionPolicy() string {
	extensions := append([]string(nil), s.params.ExcludedExtensions...)
	sort.Strings(extensions)
	return familyHash([]byte(strings.Join(extensions, ",")))
}
func (s *ResidentFrontier) nextSequence(ctx context.Context) (int64, error) {
	s.sequenceMu.Lock()
	defer s.sequenceMu.Unlock()
	if s.sequenceNext == s.sequenceEnd {
		var first uint64
		owner := s.manifest.route("resident-sequence")
		err := s.lab.WithURLMutation(owner, func(e Engine) error {
			upper := s.sequenceSeed
			raw, err := e.Get(ctx, []byte("resident/sequence-upper"))
			if err == nil {
				if len(raw) != 8 {
					return errors.New("invalid resident sequence watermark")
				}
				upper = max(upper, readResidentSequence(raw))
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if upper > math.MaxInt64-65536 {
				return errors.New("resident sequence space exhausted")
			}
			first = upper + 1
			return e.Commit(ctx, []Mutation{{Record: Record{[]byte("resident/sequence-upper"), number(upper + 65536)}}})
		})
		if err != nil {
			return 0, err
		}
		s.sequenceNext, s.sequenceEnd = first, first+65536
	}
	value := s.sequenceNext
	s.sequenceNext++
	return int64(value), nil
}
func (s *ResidentFrontier) acquireCapacity(canonical string) bool {
	s.capacity.Lock()
	defer s.capacity.Unlock()
	if s.active >= int64(s.params.MaxPending) || s.sites[canonical] >= int64(s.params.MaxPendingPerOrigin) {
		return false
	}
	s.active++
	s.sites[canonical]++
	return true
}
func (s *ResidentFrontier) releaseCapacity(canonical string) {
	s.capacity.Lock()
	defer s.capacity.Unlock()
	s.active--
	s.sites[canonical]--
	if s.sites[canonical] == 0 {
		delete(s.sites, canonical)
	}
}

// lookupCurrent reads owner-held active state first. An explicit exact cold
// lookup is needed only for discovery of an inactive/previously unseen URL.
func (s *ResidentFrontier) lookupCurrent(ctx context.Context, uri string) (Owner, ResidentCurrent, bool, error) {
	owner, actor, err := s.owner(uri)
	if err != nil {
		return owner, ResidentCurrent{}, false, err
	}
	current, err := actor.CurrentRequest(ctx, uri)
	if err == nil {
		return owner, current, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return owner, current, false, err
	}
	found := false
	err = s.lab.WithReadView(ctx, owner, func(r Reader) error {
		prefix := residentExactPrefix(uri)
		var after []byte
		for {
			rows, err := r.Scan(ctx, prefix, after, 128)
			if err != nil {
				return err
			}
			for _, entry := range rows {
				if len(entry.Key) != len(prefix)+8 {
					return errors.New("invalid exact resident identity")
				}
				id := int64(readResidentSequence(entry.Key[len(prefix):]))
				raw, err := r.Get(ctx, residentRecordKey(id))
				if err != nil {
					return err
				}
				var identity Pending
				if err = json.Unmarshal(raw, &identity); err != nil {
					return err
				}
				if identity.URI == uri {
					if found {
						return errors.New("duplicate exact resident identity")
					}
					current, err = LoadResidentCurrent(ctx, r, id, s.policy)
					if err != nil {
						return err
					}
					found = true
				}
				after = entry.Key
			}
			if len(rows) < 128 {
				return nil
			}
		}
	})
	return owner, current, found, err
}
func (s *ResidentFrontier) Admit(ctx context.Context, request message.FetcherRequest) error {
	_, err := s.admitRequests(ctx, []message.FetcherRequest{request}, nil, 0)
	return err
}

// A mailbox supplies up to32 variants of one exact URL. All provenance/better
// path decisions and consumed positions share the final owner's journal commit.
func (s *ResidentFrontier) admitRequests(ctx context.Context, input []message.FetcherRequest, consumption *ResidentMailboxConsumption, targetID int64) (int, error) {
	if len(input) < 1 || len(input) > 32 {
		return 0, errorsLimit
	}
	if err := s.healthError(); err != nil {
		return 0, err
	}
	requests := append([]message.FetcherRequest(nil), input...)
	var uri string
	for i := range requests {
		r := &requests[i]
		canonical, err := frontiermodel.Normalize(r.URI, "")
		if err != nil || r.Depth < 0 || r.Hops < 0 {
			return 0, errors.New("invalid discovery traversal metadata")
		}
		r.URI = canonical
		if i == 0 {
			uri = canonical
		}
		if canonical != uri {
			return 0, errors.New("one URL required for atomic mailbox admission")
		}
		if err = s.policy.Check(uri); err != nil {
			return 0, err
		}
		if util.URLFileExcluded(uri, s.params.ExcludedExtensions) {
			return 0, frontier.ErrRejected
		}
		for _, source := range []*string{&r.Origin, &r.ScopeRoot} {
			if *source == "" {
				continue
			}
			if err = s.policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
				*source = ""
			} else if err != nil {
				return 0, err
			}
		}
	}
	owner, current, exists, err := s.lookupCurrent(ctx, uri)
	if err != nil {
		return 0, err
	}
	if targetID != 0 && exists && current.Record.ID != targetID {
		return 0, errors.New("mailbox URL identity differs from retained URL")
	}
	id := current.Record.ID
	var sequence int64
	if !exists {
		s.capacity.Lock()
		full := s.active >= int64(s.params.MaxPending) || s.sites[site.Key(uri)] >= int64(s.params.MaxPendingPerOrigin)
		s.capacity.Unlock()
		if full {
			return 0, frontier.ErrCapacity
		}
		sequence, err = s.nextSequence(ctx)
		if err != nil {
			return 0, err
		}
		ref, err := describeStagedReference(uri)
		if err != nil {
			return 0, err
		}
		ref.ID = targetID
		var refs []IdentityRef
		err = s.policy.Guard(uri, func() error { var e error; refs, e = s.lab.InternReferences(ctx, []IdentityRef{ref}); return e })
		if err != nil {
			return 0, err
		}
		id = refs[0].ID
	}
	var result frontier.Candidate
	var needsSlot bool
	plan := func(tx *evidenceTransaction) error {
		if tx != nil {
			key := site.Key(uri)
			if err := tx.Exists([]byte("trap/allow/" + key)); err != nil {
				if err != frontier.ErrEvidenceMissing {
					return err
				}
				if err = tx.Exists([]byte("trap/blocked/" + key)); err == nil {
					return frontier.ErrTrapExcluded
				} else if err != frontier.ErrEvidenceMissing {
					return err
				}
			}
		}
		var classifier *frontier.EvidenceClassifier
		if tx != nil {
			classifier = s.detector.analyzer.NewClassifier(tx)
		}
		var previous *frontier.Candidate
		if exists {
			copy := current.Record.Candidate
			copy.Origins = append([]int64(nil), copy.Origins...)
			previous = &copy
		}
		needsSlot = false
		for _, request := range requests {
			classified := frontier.Candidate{Request: request, State: "pending", Sequence: sequence}
			if previous != nil {
				classified = *previous
				classified.Origins = append([]int64(nil), classified.Origins...)
			}
			if classifier != nil && s.detector.analyzer.Repeated.Mode != "off" {
				if classified.NormalPinned || request.Origin == "" {
					classified.NormalPinned = true
					if classified.Terminal == 0 {
						classified.Repeated = false
					}
				} else if classified.Terminal == 0 || request.Origin != classified.Request.Origin {
					lookup := classifier.ForCandidate(len(classified.Origins))
					if err := lookup.MergeOrigins(&classified, request.Origin); err != nil {
						return err
					}
					if classified.Terminal == 0 {
						repeated, err := lookup.IsRepeated(classified)
						if err != nil {
							return err
						}
						classified.Repeated = repeated
					}
				}
			} else if classified.Terminal == 0 {
				classified.Repeated = false
				if request.Origin == "" {
					classified.NormalPinned = true
				}
			}
			var before *frontier.Candidate
			if previous != nil {
				before = &classified
			}
			decision, err := frontiermodel.PlanAdmission(before, request, s.exclusionPolicy(), sequence, s.now().UnixNano(), types.NewV4)
			if err != nil {
				return err
			}
			if previous == nil {
				decision.Candidate.NormalPinned, decision.Candidate.Repeated, decision.Candidate.Origins = classified.NormalPinned, classified.Repeated, classified.Origins
			}
			needsSlot = needsSlot || decision.NeedsSlot
			result = decision.Candidate
			previous = &result
		}
		return nil
	}
	commit := func() error {
		if consumption == nil && exists {
			neutral := true
			for _, request := range requests {
				neutral = neutral && frontiermodel.StateNeutralDiscovery(current.Record.Candidate, request, s.exclusionPolicy())
			}
			if neutral {
				refs := []string{uri}
				for _, request := range requests {
					refs = append(refs, request.Origin, request.ScopeRoot)
				}
				return s.policy.GuardMany(refs, func() error { return ctx.Err() })
			}
		}
		if needsSlot && !s.acquireCapacity(site.Key(uri)) {
			return frontier.ErrCapacity
		}
		committed := false
		defer func() {
			if needsSlot && !committed {
				s.releaseCapacity(site.Key(uri))
			}
		}()
		record := CandidateRecord{ID: id, Candidate: result}
		row, err := CandidatePending(record)
		if err != nil {
			return err
		}
		version := current.Revision
		change := ResidentChange{Row: row, State: residentMetadataState(result), ExpectedRevision: &version}
		if needsSlot {
			// Activation imports the current cold reward under the same logical
			// fence as metadata writers. The last request can leave active memory
			// between preparation and commit; never seed it from a stale cache hint.
			key := []byte("site_reward/" + row.Site)
			release := s.lab.lockEvidenceKeys(checkedOperation{Reads: []checkedRead{{Owner: owner, Key: key}}})
			defer release()
			reward, err := readResidentReward(ctx, s.engines[owner.Shard], row.Site)
			if err != nil {
				return err
			}
			change.SiteReward = &reward
		}

		effect, err := CandidateDigest(record)
		if err != nil {
			return err
		}
		operation := fmt.Sprintf("admit/%d/%d/%s/%s", id, current.Revision, familyHash(mustAdmissionJSON(requests)), effect)
		if consumption != nil {
			_, err = s.actors[owner.Shard].ApplyFromMailbox(ctx, operation, change, consumption)
		} else {
			_, err = s.actors[owner.Shard].ApplyRevision(ctx, operation, []ResidentChange{change})
		}
		if err != nil {
			// A cancelled/failed synchronous write can be uncertain. Preserve its
			// capacity reservation and expose failure until owner recovery resolves
			// it; do not make that slot available to a second admission.
			if !errors.Is(err, ErrReadChanged) && !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) {
				s.failure.CompareAndSwap(nil, &workerStorageFailure{err: err})
				committed = true
			}
			return err
		}
		committed = true
		return nil
	}
	if s.detector != nil {
		err = s.detector.readWithApply(ctx, func(tx *evidenceTransaction) error { return plan(tx) }, commit)
	} else {
		if err = plan(nil); err == nil {
			err = commit()
		}
	}
	if err != nil {
		return 0, err
	}
	return len(requests), nil
}
func mustAdmissionJSON(requests []message.FetcherRequest) []byte {
	raw, _ := json.Marshal(requests)
	return raw
}
