package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func (s *WorkerStore) owners() []Owner {
	s.lab.manifestMu.Lock()
	defer s.lab.manifestMu.Unlock()
	return append([]Owner(nil), s.lab.manifest.Owners...)
}

// walkNamespace drops each committed read view before acquiring writer ownership.
// Exclusive seek keys survive deletion and memory is bounded by 128 records.
func (s *WorkerStore) walkNamespace(ctx context.Context, prefix string, visit func(Owner, Record) error) error {
	for _, owner := range s.owners() {
		var after []byte
		for {
			var rows []Record
			err := s.lab.WithReadView(ctx, owner, func(r Reader) error { var err error; rows, err = r.Scan(ctx, []byte(prefix), after, 128); return err })
			if err != nil {
				return err
			}
			for _, row := range rows {
				if err = ctx.Err(); err != nil {
					return err
				}
				if err = visit(owner, row); err != nil {
					return err
				}
				protection.CleanupScanned(ctx, 1)
			}
			if len(rows) < 128 {
				break
			}
			after = append(after[:0], rows[len(rows)-1].Key...)
		}
	}
	return nil
}

func (s *WorkerStore) purgeStageChunk(ctx context.Context, owner Owner, row Record, match func(string) bool) error {
	var chunk stagedEnvelope
	if err := json.Unmarshal(row.Value, &chunk); err != nil {
		return err
	}
	events, err := s.lab.loadStageChunk(ctx, owner, chunk.Receipt, true)
	if errors.Is(err, ErrNotFound) {
		// A concurrent successful admission may have deleted the whole chunk.
		return s.lab.WithReadView(ctx, owner, func(r Reader) error {
			_, e := r.Get(ctx, row.Key)
			if errors.Is(e, ErrNotFound) {
				return nil
			}
			if e != nil {
				return e
			}
			return err
		})
	}
	if err != nil {
		return err
	}
	mapped := map[uint8]StagedEvent{}
	for _, event := range events {
		mapped[event.Position] = event
	}
	changed := false
	kept := make([]packedEvent, 0, len(chunk.Events))
	for _, event := range chunk.Events {
		full, ok := mapped[event.Position]
		if !ok {
			return errors.New("purge lost original staged position")
		}
		if match(full.Target.URI) {
			changed = true
			continue
		}
		if full.Source.URI != "" && match(full.Source.URI) {
			event.Source = stagedRef{}
			event.Request.Origin = ""
			event.SourceEvidenceID = 0
			event.SourceRepeated = false
			changed = true
		}
		if full.Scope.URI != "" && match(full.Scope.URI) {
			event.Scope = stagedRef{}
			event.Request.ScopeRoot = ""
			changed = true
		}
		kept = append(kept, event)
	}
	if !changed {
		return nil
	}
	chunk.Events = kept
	return s.lab.WithURLMutation(owner, func(e Engine) error {
		current, err := e.Get(ctx, row.Key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(current, row.Value) {
			return protection.ErrChanged
		}
		ackKey := append([]byte("stage/ack/"), stageKey(chunk.Receipt)[len("stage/chunk/"):]...)
		var ack [16]byte
		if raw, err := e.Get(ctx, ackKey); err == nil {
			if len(raw) != len(ack) {
				return errors.New("invalid purge acknowledgment bitmap")
			}
			copy(ack[:], raw)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		remaining := 0
		for _, event := range kept {
			if ack[event.Position/8]&(1<<(event.Position%8)) == 0 {
				remaining++
			}
		}
		oldRemaining := 0
		var original stagedEnvelope
		if err = json.Unmarshal(current, &original); err != nil {
			return err
		}
		for _, event := range original.Events {
			if ack[event.Position/8]&(1<<(event.Position%8)) == 0 {
				oldRemaining++
			}
		}
		buffer := newBufferedEngine(e)
		chunkDelta := int64(0)
		if remaining == 0 {
			chunkDelta = -1
			if err = buffer.Commit(ctx, []Mutation{{Record: Record{Key: row.Key}, Delete: true}, {Record: Record{Key: ackKey}, Delete: true}}); err != nil {
				return err
			}
		} else {
			raw, err := json.Marshal(chunk)
			if err != nil {
				return err
			}
			if err = buffer.Commit(ctx, []Mutation{{Record: Record{row.Key, raw}}}); err != nil {
				return err
			}
		}
		if err = adjustStageCounts(ctx, buffer, int64(remaining-oldRemaining), chunkDelta); err != nil {
			return err
		}
		return buffer.Flush(ctx)
	})
}

// PurgeMatching is restart-safe: successful chunks/rows need no rewrite on a
// repeated pass. It preserves unrelated URL identities and run/queue ownership.
// The workspace policy must already enforce the captured target set.
func (s *WorkerStore) PurgeMatching(ctx context.Context, match func(string) bool) error {
	if s.lab.memoryOnlyDiagnostic.Load() {
		return errDiagnosticPhysicalCleanup
	}
	if match == nil {
		return errors.New("immutable purge predicate required")
	}
	if s.detector != nil {
		if err := s.lab.cleanDetectorMetadata(ctx, match, false); err != nil {
			return err
		}
	} else {
		if err := s.walkNamespace(ctx, "family/", func(_ Owner, _ Record) error { return errors.New("native family-part purge adapter not installed") }); err != nil {
			return err
		}
	}
	if err := s.PurgeURLState(ctx, match); err != nil {
		return err
	}

	if s.evidence != nil {
		return s.evidence.PurgeMatching(ctx, match)
	}
	return ctx.Err()
}

// PurgeURLState is a scoped maintenance capability. It excludes detector and
// report owners; callers must compose their independent destination proofs.
func (s *WorkerStore) PurgeURLState(ctx context.Context, match func(string) bool) error {
	if s.lab.memoryOnlyDiagnostic.Load() {
		return errDiagnosticPhysicalCleanup
	}
	if match == nil {
		return errors.New("immutable purge predicate required")
	}

	if err := s.walkNamespace(ctx, "stage/chunk/", func(owner Owner, row Record) error { return s.purgeStageChunk(ctx, owner, row, match) }); err != nil {
		return err
	}
	if err := s.walkNamespace(ctx, "native/outcome/", func(owner Owner, row Record) error {
		var receipt outcomeReceipt
		if err := json.Unmarshal(row.Value, &receipt); err != nil {
			return err
		}
		if receipt.URLID == 0 {
			return nil
		}
		return s.lab.WithURLMutation(owner, func(e Engine) error {
			raw, err := e.Get(ctx, identity("url/", receipt.URLID))
			if err != nil {
				return err
			}
			var fixed coldIdentity
			if err = json.Unmarshal(raw, &fixed); err != nil {
				return err
			}
			if !match(fixed.URI) {
				return nil
			}
			return e.Commit(ctx, []Mutation{{Record: Record{Key: row.Key}, Delete: true}})
		})
	}); err != nil {
		return err
	}
	if err := s.walkNamespace(ctx, "url/", func(owner Owner, row Record) error {
		var fixed coldIdentity
		if err := json.Unmarshal(row.Value, &fixed); err != nil {
			return err
		}
		id, err := decodeIdentityKey(row.Key, "url/")
		if err != nil {
			return err
		}
		if match(fixed.URI) {
			return s.deleteBlockedIdentity(ctx, owner, id)
		}
		return nil
	}); err != nil {
		return err
	}
	// Provenance is stored in the hot state itself. Scanning it once avoids
	// reloading both the cold identity and hot record for every unrelated URL.
	// Only an affected record joins the current authoritative mutation path.
	if err := s.walkNamespace(ctx, "state/", func(owner Owner, row Record) error {
		id, p, c, err := stateProvenance(row)
		if err != nil {
			return err
		}
		affected := false
		for _, ref := range []string{c.Candidate.Request.Origin, c.Candidate.Request.ScopeRoot} {
			if ref != "" && match(ref) {
				affected = true
				break
			}
		}
		if !affected && c.Candidate.Request.URI == "" {
			return nil
		}
		var fixed coldIdentity
		err = s.lab.WithReadView(ctx, owner, func(r Reader) error {
			raw, err := r.Get(ctx, identity("url/", id))
			if errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			return json.Unmarshal(raw, &fixed)
		})
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p.URI, p.Origin, p.Site = fixed.URI, fixed.Origin, fixed.Site
		if _, err = CandidateFromPending(p); err != nil {
			return err
		}
		if !affected {
			return nil
		}
		if err = s.policy.Check(fixed.URI); errors.Is(err, protection.ErrBlocked) {
			return nil
		} else if err != nil {
			return err
		}
		_, err = s.mutate(ctx, fixed.URI, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
			return current, nil
		})
		return err
	}); err != nil {
		return err
	}

	if err := s.walkNamespace(ctx, "origin-delay/", func(owner Owner, row Record) error {
		var delay originDelay
		if err := json.Unmarshal(row.Value, &delay); err != nil {
			return err
		}
		if !match(delay.Origin + "/") {
			return nil
		}
		return s.lab.WithURLMutation(owner, func(e Engine) error {
			return e.Commit(ctx, []Mutation{
				{Record: Record{Key: row.Key}, Delete: true},
				{Record: Record{Key: dueKey(delay.Origin, delay.Until)}, Delete: true},
				{Record: Record{Key: append([]byte("native/failures/"), originID(delay.Origin)...)}, Delete: true},
			})
		})
	}); err != nil {
		return err
	}
	if err := s.walkNamespace(ctx, "native/origin-capture/", func(owner Owner, row Record) error {
		var capture struct {
			Origin string `json:"origin"`
		}
		if err := json.Unmarshal(row.Value, &capture); err != nil {
			return err
		}
		if !match(capture.Origin + "/") {
			return nil
		}
		return s.lab.Commit(ctx, owner, []Mutation{
			{Record: Record{Key: row.Key}, Delete: true},
			{Record: Record{Key: append([]byte("native/failures/"), originID(capture.Origin)...)}, Delete: true},
		})
	}); err != nil {
		return err
	}
	return ctx.Err()
}

func decodeIdentityKey(raw []byte, prefix string) (int64, error) {
	if len(raw) != len(prefix)+8 || !bytes.HasPrefix(raw, []byte(prefix)) {
		return 0, fmt.Errorf("invalid %s identity key", prefix)
	}
	var id uint64
	for _, b := range raw[len(prefix):] {
		id = id<<8 | uint64(b)
	}
	if id == 0 || id>>63 != 0 {
		return 0, errors.New("invalid positive URL identity")
	}
	return int64(id), nil
}

// VerifyNoMatches checks authoritative payloads and derived scheduling views.
// Opaque input/ack receipt digests are replay fences, not retained URL content.
func (s *WorkerStore) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	if s.lab.memoryOnlyDiagnostic.Load() {
		return errDiagnosticPhysicalCleanup
	}
	if match == nil {
		return errors.New("immutable verification predicate required")
	}
	if err := s.VerifyURLState(ctx, match); err != nil {
		return err
	}
	if s.detector == nil {
		if err := s.walkNamespace(ctx, "family/", func(Owner, Record) error { return errors.New("native family-part verification adapter not installed") }); err != nil {
			return err
		}
	}

	if s.detector != nil {
		if err := s.lab.cleanDetectorMetadata(ctx, match, true); err != nil {
			return err
		}
	}
	if s.evidence != nil {
		return s.evidence.VerifyNoMatches(ctx, match)
	}
	return ctx.Err()
}

// VerifyURLState covers the URL identity, ordering, staging and retry owner only.
// It cannot establish detector, request-queue or workspace cleanup completion.
func (s *WorkerStore) VerifyURLState(ctx context.Context, match func(string) bool) error {
	if s.lab.memoryOnlyDiagnostic.Load() {
		return errDiagnosticPhysicalCleanup
	}
	if match == nil {
		return errors.New("immutable verification predicate required")
	}

	fail := func(raw string) error {
		if raw != "" && match(raw) {
			return errors.New("protected destination remains in native frontier")
		}
		return nil
	}
	checkHead := func(raw []byte) error {
		var h Head
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if err := fail(h.Origin + "/"); err != nil {
			return err
		}
		return fail(site.HTTPURL(h.Site))
	}
	for _, prefix := range []string{"url/", "state/", "stage/chunk/", "origin-delay/", "origin-due/", "head/", "origin-head/", "native/active/", "native/reserved/", "native/retry/", "native/parked/", dispatchedPrefix, "native/outcome/", "native/origin-capture/"} {
		err := s.walkNamespace(ctx, prefix, func(owner Owner, row Record) error {
			switch prefix {
			case dispatchedPrefix:
				return s.lab.WithReadView(ctx, owner, func(r Reader) error {
					current, err := r.Get(ctx, row.Key)
					if errors.Is(err, ErrNotFound) {
						return nil
					}
					if err != nil {
						return err
					}
					var ids []int64
					if err = json.Unmarshal(current, &ids); err != nil {
						return err
					}
					for _, id := range ids {
						candidate, err := LoadPending(ctx, r, id)
						if err != nil {
							return err
						}
						if err = fail(candidate.URI); err != nil {
							return err
						}
					}
					return nil
				})
			case "url/":
				var fixed coldIdentity
				if err := json.Unmarshal(row.Value, &fixed); err != nil {
					return err
				}
				return fail(fixed.URI)
			case "state/":
				id, p, c, err := stateProvenance(row)
				if err != nil {
					return err
				}
				for _, raw := range []string{p.URI, p.Origin, c.Candidate.Request.URI, c.Candidate.Request.Origin, c.Candidate.Request.ScopeRoot} {
					if err = fail(raw); err != nil {
						return err
					}
				}
				// Native states omit the canonical URI. It was verified in
				// the preceding cold-identity pass. Legacy/custom states that
				// repeat it still get the original identity consistency check.
				if c.Candidate.Request.URI == "" {
					return nil
				}
				return s.lab.WithReadView(ctx, owner, func(r Reader) error {
					raw, err := r.Get(ctx, identity("url/", id))
					if errors.Is(err, ErrNotFound) {
						return nil
					}
					if err != nil {
						return err
					}
					var fixed coldIdentity
					if err = json.Unmarshal(raw, &fixed); err != nil {
						return err
					}
					p.URI, p.Origin, p.Site = fixed.URI, fixed.Origin, fixed.Site
					_, err = CandidateFromPending(p)
					return err
				})

			case "stage/chunk/":
				var chunk stagedEnvelope
				if err := json.Unmarshal(row.Value, &chunk); err != nil {
					return err
				}
				events, err := s.lab.loadStageChunk(ctx, owner, chunk.Receipt, true)
				if errors.Is(err, ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				for _, e := range events {
					for _, raw := range []string{e.Target.URI, e.Source.URI, e.Scope.URI, e.Request.URI, e.Request.Origin, e.Request.ScopeRoot} {
						if err = fail(raw); err != nil {
							return err
						}
					}
				}
				return nil
			case "native/origin-capture/":
				var capture struct {
					Origin string `json:"origin"`
				}
				if err := json.Unmarshal(row.Value, &capture); err != nil {
					return err
				}
				return fail(capture.Origin + "/")
			case "origin-delay/", "origin-due/":
				var delay originDelay
				if err := json.Unmarshal(row.Value, &delay); err != nil {
					return err
				}
				return fail(delay.Origin + "/")
			case "origin-head/":
				var h hotHead
				if err := json.Unmarshal(row.Value, &h); err != nil {
					return err
				}
				return checkHead(h.View)
			case "head/", "native/active/", "native/reserved/", "native/retry/", "native/parked/":
				return checkHead(row.Value)
			case "native/outcome/":
				var receipt outcomeReceipt
				if err := json.Unmarshal(row.Value, &receipt); err != nil {
					return err
				}
				if receipt.Host != "" {
					return fail("http://" + receipt.Host + "/")
				}
				return nil
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// stateProvenance decodes metadata already returned by the bounded state scan.
// It validates identity/generation without fetching the same row a second time.
// The caller still validates a nonempty embedded URI against its cold identity.
func stateProvenance(row Record) (int64, Pending, CandidateRecord, error) {
	id, err := decodeIdentityKey(row.Key, "state/")
	if err != nil {
		return 0, Pending{}, CandidateRecord{}, err
	}
	var p Pending
	if err = json.Unmarshal(row.Value, &p); err != nil {
		return 0, p, CandidateRecord{}, err
	}
	if p.ID != id {
		return 0, p, CandidateRecord{}, errors.New("conflicting native state identity")
	}
	var c CandidateRecord
	c.ID = id
	if err = json.Unmarshal(p.Payload, &c.Candidate); err != nil {
		return 0, p, c, err
	}
	if string(c.Candidate.Request.FrontierGeneration) != p.Generation {
		return 0, p, c, errors.New("conflicting candidate generation")
	}
	return id, p, c, nil
}
