package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

func (s *WorkerStore) reference(ctx context.Context, raw string) (IdentityRef, error) {
	if raw == "" {
		return IdentityRef{}, nil
	}
	uri, err := frontiermodel.Normalize(raw, "")
	if err != nil {
		return IdentityRef{}, err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return IdentityRef{}, err
	}
	ref := IdentityRef{URI: uri, Origin: u.Scheme + "://" + u.Host, Site: site.Key(uri)}
	owner, err := s.lab.routeCapturedSite(ref.Site)
	if err != nil {
		return ref, err
	}
	err = s.lab.WithReadView(ctx, owner, func(r Reader) error { var err error; ref.ID, _, err = lookupIdentity(ctx, r, uri); return err })
	return ref, err
}

func describeStagedReference(raw string) (IdentityRef, error) {
	if raw == "" {
		return IdentityRef{}, nil
	}
	uri, err := frontiermodel.Normalize(raw, "")
	if err != nil {
		return IdentityRef{}, err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return IdentityRef{}, err
	}
	return IdentityRef{URI: uri, Origin: u.Scheme + "://" + u.Host, Site: site.Key(uri)}, nil
}

func (s *WorkerStore) StageDiscovery(ctx context.Context, id string, requests []message.FetcherRequest) error {
	if err := s.HealthError(); err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(id))
	for start := 0; start < len(requests); start += 128 {
		input, err := json.Marshal(requests[start:min(start+128, len(requests))])
		if err != nil {
			return err
		}
		upstream := sha256.Sum256(input)
		var events []StagedEvent
		var known []bool
		deliverySite := ""
		cache := map[string]IdentityRef{}
		// One receipt chunk has at most 128 sources. Resolve each source's
		// prepared evidence once, just like its canonical identity. Reopening
		// and decoding the same family for every outgoing URL made this a
		// substantial CPU cost on captured pages. Admission still classifies
		// against current evidence at its authoritative mutation boundary.
		var sourceEvidence func(context.Context, string) (int64, bool, error)
		if s.evidence != nil {
			sourceEvidence = cachedStageSources(func(ctx context.Context, raw string) (int64, bool, error) {
				started := time.Now()
				defer s.measurePhase("native_stage_source", started)
				return s.evidenceSource(ctx, raw)
			})
		}
		lookup := func(raw string) (IdentityRef, error) {
			if ref, ok := cache[raw]; ok {
				return ref, nil
			}
			started := time.Now()
			ref, err := describeStagedReference(raw)
			if err == nil && s.lab.finishKnownDiscoveries.Load() {
				ref, err = s.reference(ctx, raw)
			}
			s.measurePhase("native_stage_identity", started)
			if err == nil {
				cache[raw] = ref
			}
			return ref, err
		}
		for i := start; i < min(start+128, len(requests)); i++ {
			r := requests[i]
			if r.Depth < 0 || r.Hops < 0 {
				return errors.New("negative traversal depth")
			}
			uri, err := frontiermodel.Normalize(r.URI, "")
			if err != nil {
				return err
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

			for _, ref := range []*string{&r.Origin, &r.ScopeRoot} {
				if *ref == "" {
					continue
				}
				if err = s.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
					*ref = ""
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
			var sourceID int64
			var repeated bool
			if sourceEvidence != nil && r.Origin != "" {
				sourceID, repeated, err = sourceEvidence(ctx, r.Origin)
				if err != nil {
					return err
				}
			}
			coalescible := false
			if s.lab.finishKnownDiscoveries.Load() && target.ID > 0 {
				coalescible, err = s.knownDiscoveryCoalescible(ctx, target, r)
				if err != nil {
					return err
				}
			}
			known = append(known, coalescible)
			events = append(events, StagedEvent{Position: uint8(i - start), Target: target, Source: source, Scope: scope, SourceEvidenceID: sourceID, SourceRepeated: repeated, Request: r})
		}
		receipt := fmt.Sprintf("discovery/%x/%08d", digest, start)
		fence := preparedDiscoveryFence(s.policy)
		commitStarted := time.Now()
		if s.lab.finishKnownDiscoveries.Load() {
			err = s.finishKnownDiscoveryChunk(ctx, receipt, deliverySite, events, known, fence, &upstream)
		} else {
			_, err = s.lab.stageChunk(ctx, receipt, deliverySite, events, fence, &upstream)
		}
		s.measurePhase("native_stage_commit", commitStarted)
		if err != nil {
			return err
		}
	}
	return nil
}

// The cache belongs to one bounded preparation, never to a worker or policy
// revision. Errors are not cached and cancellation remains observable on hits.
func cachedStageSources(resolve func(context.Context, string) (int64, bool, error)) func(context.Context, string) (int64, bool, error) {
	type source struct {
		id       int64
		repeated bool
	}
	cache := make(map[string]source)
	return func(ctx context.Context, uri string) (int64, bool, error) {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		if value, ok := cache[uri]; ok {
			return value.id, value.repeated, nil
		}
		id, repeated, err := resolve(ctx, uri)
		if err == nil && len(cache) < 128 {
			cache[uri] = source{id, repeated}
		}
		return id, repeated, err
	}
}

// DrainDiscovery uses a persisted chunk cursor on each physical owner. A full
// destination does not pin the pass to its prefix. Admission commits before its
// original staged position acknowledges, so interruption replays the same work.
func (s *WorkerStore) DrainDiscovery(ctx context.Context, limit int) (int, error) {
	if limit < 1 {
		return 0, errorsLimit
	}
	limit = min(limit, 128)
	if err := s.HealthError(); err != nil {
		return 0, err
	}
	s.lab.manifestMu.Lock()
	owners := append([]Owner(nil), s.lab.manifest.Owners...)
	s.lab.manifestMu.Unlock()
	done := 0
	visited := 0
	first := int(s.stageNext.Add(1)-1) % len(owners)
	for turn := range owners {
		owner := owners[(first+turn)%len(owners)]
		if visited >= limit {
			break
		}
		var cursor []byte
		var chunks []Record
		err := s.lab.WithReadView(ctx, owner, func(r Reader) error {
			var err error
			cursor, err = r.Get(ctx, []byte("native/stage-cursor"))
			if errors.Is(err, ErrNotFound) {
				cursor = nil
			} else if err != nil {
				return err
			}
			if !validStageCursor(cursor) {
				return errors.New("invalid native staging cursor")
			}
			chunks, err = r.Scan(ctx, []byte("stage/chunk/"), cursor, 1)
			return err
		})
		if err != nil {
			return done, err
		}
		if len(chunks) == 0 {
			if len(cursor) > 0 {
				if err = s.lab.Commit(ctx, owner, []Mutation{{Record: Record{Key: []byte("native/stage-cursor")}, Delete: true}}); err != nil {
					return done, err
				}
			}
			continue
		}
		var envelope stagedEnvelope
		if err = json.Unmarshal(chunks[0].Value, &envelope); err != nil {
			return done, err
		}
		loadStarted := time.Now()
		events, err := s.lab.LoadStageChunk(ctx, owner, envelope.Receipt)
		s.measurePhase("native_discovery_load", loadStarted)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				changed := false
				check := s.lab.WithReadView(ctx, owner, func(r Reader) error {
					current, e := r.Get(ctx, chunks[0].Key)
					if errors.Is(e, ErrNotFound) {
						changed = true
						return nil
					}
					if e != nil {
						return e
					}
					changed = !bytes.Equal(current, chunks[0].Value)
					return nil
				})
				if check != nil {
					return done, check
				}
				if changed {
					return done, nil
				}
			}
			return done, err
		}
		var admitted []uint8
		selected := events[:min(len(events), limit-visited)]
		requests := make([]message.FetcherRequest, len(selected))
		for i, event := range selected {
			requests[i] = event.Request
		}
		// Captured legacy backlog is reduced once through this path. Fresh
		// discoveries retain ordinary admission without an extra state probe.
		neutral := make([]bool, len(requests))
		if envelope.LegacyReduction {
			neutral, err = s.neutralStagedDiscoveries(ctx, requests)
			if err != nil {
				return done, err
			}
		}
		results := make([]error, len(requests))
		var residual []message.FetcherRequest
		var residualPositions []int
		for i, r := range requests {
			if !neutral[i] {
				residual = append(residual, r)
				residualPositions = append(residualPositions, i)
			}
		}
		for i, result := range s.AdmitBatch(ctx, residual) {
			results[residualPositions[i]] = result
		}
		visited += len(selected)
		for i, event := range selected {
			err = results[i]
			s.measureDiscoveryAdmission(err)
			if errors.Is(err, frontier.ErrCapacity) || errors.Is(err, frontier.ErrTrapExcluded) || errors.Is(err, errPreparedEvidenceChanged) {
				continue
			}
			if err != nil && !errors.Is(err, frontier.ErrRejected) && !errors.Is(err, protection.ErrBlocked) {
				return done, err
			}
			admitted = append(admitted, event.Position)
		}
		if len(admitted) > 0 {
			// All destination effects are already synchronous. A single atomic
			// bitmap/receipt commit transfers this bounded subset; interruption
			// before it replays admissions, never loses the remaining positions.
			digest := sha256.Sum256(admitted)
			// A new operation namespace keeps legacy receipts replayable: their
			// original payload did not include a durable cursor effect.
			op := fmt.Sprintf("admitted/batch-cursor/v1/%x", digest)
			n, err := s.lab.acknowledgeStagedCursor(ctx, owner, envelope.Receipt, op, admitted, chunks[0].Key)
			if err != nil {
				return done, err
			}
			done += n
			continue
		}
		if err = s.lab.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("native/stage-cursor"), chunks[0].Key}}}); err != nil {
			return done, err
		}
	}
	return done, nil
}

func (s *WorkerStore) ExcludedFileExtensions() []string {
	return append([]string(nil), s.params.ExcludedExtensions...)
}

// Source-generation locators contain only opaque receipt keys, never page text.
func validStageCursor(raw []byte) bool {
	return len(raw) == 0 || strings.HasPrefix(string(raw), "stage/chunk/")
}
