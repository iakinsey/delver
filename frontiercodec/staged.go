package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/types/message"
)

// StagedEvent preserves one discovery, including its delivery position. Equal
// destinations from different sources are NOT interchangeable acknowledgments.
// References are canonical identities; Request preserves the original wire data.
type StagedEvent struct {
	Position         uint8                  `json:"position"`
	Target           IdentityRef            `json:"target"`
	Source           IdentityRef            `json:"source"`
	Scope            IdentityRef            `json:"scope"`
	SourceEvidenceID int64                  `json:"source_evidence_id,omitempty"`
	SourceRepeated   bool                   `json:"source_repeated,omitempty"`
	Request          message.FetcherRequest `json:"request"`
}

type stagedRef struct {
	ID     int64  `json:"i"`
	Bucket uint16 `json:"b"`
}
type packedEvent struct {
	Position         uint8                  `json:"p"`
	Target           stagedRef              `json:"t"`
	Source           stagedRef              `json:"s"`
	Scope            stagedRef              `json:"c"`
	SourceEvidenceID int64                  `json:"e,omitempty"`
	SourceRepeated   bool                   `json:"r,omitempty"`
	Request          message.FetcherRequest `json:"q"`
}
type stagedEnvelope struct {
	LegacyReduction bool          `json:"legacy_reduction,omitempty"`
	Version         int           `json:"v"`
	Receipt         string        `json:"receipt"`
	DeliveryBucket  uint16        `json:"delivery_bucket"`
	Events          []packedEvent `json:"events"`
}

func stageKey(receipt string) []byte {
	h := sha256.Sum256([]byte(receipt))
	return []byte("stage/chunk/" + hex.EncodeToString(h[:]))
}
func stageReceiptKey(receipt string) []byte {
	h := sha256.Sum256([]byte(receipt))
	return []byte("stage/receipt/" + hex.EncodeToString(h[:]))
}

// StageChunk is an isolated prototype, not an application acknowledgment. The
// caller retains the upstream delivery until all required effects commit.
// deliverySite must be durably pinned with the original delivery routing.
// Source-site-local identity creation and staging share ONE synchronous batch.
// The fence must execute its closure under the existing protection write fence;
// the lab deliberately does not invent a second protection policy. Neither a
// changed replay nor a late block may replace a committed chunk.
func (l *Lab) StageChunk(ctx context.Context, receipt string, deliverySite string, events []StagedEvent, fence func([]message.FetcherRequest, func() error) error) ([]ShardCommit, error) {
	return l.stagePreparedChunk(ctx, receipt, deliverySite, events, fence, nil, false, true)
}

// upstream binds application replays to original immutable wire input rather than
// policy-filtered survivors or subsequently changed classification evidence.
func (l *Lab) stageChunk(ctx context.Context, receipt string, deliverySite string, events []StagedEvent, fence func([]message.FetcherRequest, func() error) error, upstream *[32]byte) ([]ShardCommit, error) {

	return l.stageChunkOwned(ctx, receipt, deliverySite, events, fence, upstream, false)
}

func (l *Lab) stageChunkOwned(ctx context.Context, receipt, deliverySite string, events []StagedEvent, fence func([]message.FetcherRequest, func() error) error, upstream *[32]byte, owned bool) ([]ShardCommit, error) {
	return l.stagePreparedChunk(ctx, receipt, deliverySite, events, fence, upstream, owned, false)
}

func (l *Lab) stagePreparedChunk(ctx context.Context, receipt, deliverySite string, events []StagedEvent, fence func([]message.FetcherRequest, func() error) error, upstream *[32]byte, owned, legacyReduction bool) ([]ShardCommit, error) {
	return l.stagePreparedChunkRouting(ctx, receipt, deliverySite, events, fence, upstream, owned, legacyReduction, false)
}

func (l *Lab) stagePreparedChunkRouting(ctx context.Context, receipt, deliverySite string, events []StagedEvent, fence func([]message.FetcherRequest, func() error) error, upstream *[32]byte, owned, legacyReduction, residentRouting bool) ([]ShardCommit, error) {

	if deliverySite == "" || receipt == "" || len(receipt) > 512 || len(events) == 0 && upstream == nil || len(events) > 128 || fence == nil {
		return nil, errors.New("receipt, bounded events and protection write fence required")
	}
	l.manifestMu.Lock()
	m := l.manifest
	m.Owners = append([]Owner(nil), m.Owners...)
	l.manifestMu.Unlock()
	seen := [128]bool{}
	refs := make([]IdentityRef, 0, len(events)*3)
	indices := make([][3]int, len(events))
	requests := make([]message.FetcherRequest, len(events))
	validated := map[string]IdentityRef{}
	for i, event := range events {
		if event.Position >= 128 || seen[event.Position] || event.Target.URI == "" || event.Request.URI == "" || event.SourceEvidenceID < 0 || (event.Request.Origin == "") != (event.Source.URI == "") || (event.Request.ScopeRoot == "") != (event.Scope.URI == "") {
			return nil, errors.New("invalid staged position, target or evidence identity")
		}
		seen[event.Position] = true
		for _, pair := range [][2]string{{event.Request.URI, event.Target.URI}, {event.Request.Origin, event.Source.URI}, {event.Request.ScopeRoot, event.Scope.URI}} {
			if pair[0] == "" {
				continue
			}
			canonical, err := frontiermodel.Normalize(pair[0], "")
			if err != nil || canonical != pair[1] {
				return nil, errors.New("staged request and canonical reference differ")
			}
		}
		requests[i] = event.Request
		for j, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
			indices[i][j] = -1
			if ref.URI != "" {
				if old, ok := validated[ref.URI]; ok {
					if ref.ID < 0 || old.Site != ref.Site || old.Origin != ref.Origin {
						return nil, errors.New("conflicting canonical references")
					}
				} else {
					if err := validateIdentityRef(ref); err != nil {
						return nil, err
					}
					validated[ref.URI] = ref
				}
				indices[i][j] = len(refs)
				refs = append(refs, ref)
			} else if ref.ID != 0 || ref.Site != "" || ref.Origin != "" {
				return nil, errors.New("incomplete staged reference")
			}
		}
	}
	// The exported references are trusted identities, but policy must cover them
	// as well as original wire spellings. A mismatched reference cannot smuggle a
	// blocked URL into cold storage behind an allowed request.
	guarded := make([]message.FetcherRequest, len(requests), len(requests)+len(refs))
	copy(guarded, requests)
	for _, ref := range refs {
		guarded = append(guarded, message.FetcherRequest{URI: ref.URI})
	}
	// Reject blocked inputs before creating even reference-only identities.
	if err := fence(guarded, func() error { return ctx.Err() }); err != nil {
		return nil, err
	}
	// Bind the complete input to its stable delivery receipt, regardless of the
	// sites it contains. A changed retry cannot escape by changing destinations.
	// Identity descriptions are derived and validated above. Hash the original
	// requests once, without serializing their URI/origin/site three more times.
	// Streaming bounds temporary memory by one event rather than the full chunk.
	h := sha256.New()
	h.Write([]byte("stage-input/v5\x00"))
	h.Write([]byte(deliverySite))
	h.Write([]byte{0})
	encoder := json.NewEncoder(h)
	var ordered [128]*StagedEvent
	for i := range events {
		ordered[events[i].Position] = &events[i]
	}
	for _, event := range ordered {
		if event != nil {
			if err := encoder.Encode(struct {
				Position         uint8
				Request          message.FetcherRequest
				SourceEvidenceID int64
				SourceRepeated   bool
			}{event.Position, event.Request, event.SourceEvidenceID, event.SourceRepeated}); err != nil {
				return nil, err
			}
		}
	}
	var inputDigest [32]byte
	copy(inputDigest[:], h.Sum(nil))
	if upstream != nil {
		h := sha256.New()
		h.Write([]byte("stage-upstream/v1\x00"))
		h.Write([]byte(deliverySite))
		h.Write([]byte{0})
		h.Write(upstream[:])
		copy(inputDigest[:], h.Sum(nil))
	}
	deliveryBucket, err := m.CanonicalSiteBucket(deliverySite)
	if err != nil {
		return nil, err
	}
	coordinator, err := m.RouteCanonicalSite(deliverySite)
	if err != nil {
		return nil, err
	}
	// A receipt owns one bounded discovery chunk. URL identities and admitted
	// pending work remain on canonical-site shards. Keeping this transfer on its
	// distributed delivery owner avoids a separate sync for every destination
	// shard before any URL has even been admitted.
	if m.Engine == "sqlite" {
		return nil, errors.New("normalized SQLite colocated staging adapter not implemented")
	}
	if !owned {
		unlock := l.lockOperation(receipt)
		defer unlock()
	}
	replayed := false
	// Check all bounded physical owners so a corrupted retry cannot move the
	// same receipt to another site. Independent delivery IDs never share a lock.
	for _, owner := range m.Owners {
		err = l.WithReadView(ctx, owner, func(r Reader) error {
			old, err := r.Get(ctx, stageReceiptKey(receipt))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if owner != coordinator || !bytes.Equal(old, inputDigest[:]) {
				return errors.New("staged replay changed complete input or ownership")
			}
			replayed = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if replayed {
		return []ShardCommit{{Shard: coordinator.Shard, Replayed: true}}, nil
	}
	// Deduplicate only this bounded preparation, not persisted deliveries or
	// provenance. Resolve preferred legacy identities before allocating new ones.
	var unique []IdentityRef
	refPositions := map[string]int{}
	refIDs := map[int64]string{}
	for _, ref := range refs {
		if ref.ID > 0 {
			if previous, ok := refIDs[ref.ID]; ok && previous != ref.URI {
				return nil, errors.New("conflicting captured identities across shards")
			}
			refIDs[ref.ID] = ref.URI
		}
		if index, ok := refPositions[ref.URI]; ok {
			previous := unique[index]
			if previous.ID > 0 && ref.ID > 0 && previous.ID != ref.ID || previous.Site != ref.Site || previous.Origin != ref.Origin {
				return nil, errors.New("conflicting staged reference identities")
			}
			if ref.ID > 0 {
				unique[index].ID = ref.ID
			}
		} else {
			refPositions[ref.URI] = len(unique)
			unique = append(unique, ref)
		}
	}
	resolved := map[string]IdentityRef{}
	var local, external []IdentityRef
	for _, ref := range unique {
		owner, err := m.RouteCanonicalSite(ref.Site)
		if err != nil {
			return nil, err
		}
		if owner.Shard == coordinator.Shard {
			local = append(local, ref)
		} else {
			external = append(external, ref)
		}
	}
	for start := 0; start < len(external); start += 128 {
		err = fence(guarded, func() error {
			rows, err := l.InternReferences(ctx, external[start:min(start+128, len(external))])
			if err != nil {
				return err
			}
			for _, ref := range rows {
				resolved[ref.URI] = ref
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	err = fence(guarded, func() error {
		return l.WithURLMutation(coordinator, func(e Engine) (err error) {
			previous, err := e.Get(ctx, stageReceiptKey(receipt))
			if err == nil {
				if !bytes.Equal(previous, inputDigest[:]) {
					return errors.New("staged replay changed input")
				}
				replayed = true
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			buffer := newBufferedEngine(e)
			s := l.shards[coordinator.Shard]
			touched := map[uint16]bool{}
			for _, ref := range local {
				bucket, err := m.CanonicalSiteBucket(ref.Site)
				if err != nil {
					return err
				}
				touched[bucket] = true
			}
			committed := false
			defer func() {
				if !committed {
					// A failed sync has an uncertain outcome. Discard cached leases;
					// reading durable allocation watermarks on retry may burn gaps but
					// can never reuse an ID exposed by a commit that actually succeeded.
					for bucket := range touched {
						delete(s.idRanges, bucket)
					}
				}
			}()
			for start := 0; start < len(local); start += 64 {
				rows, err := l.internPart(ctx, m, coordinator, buffer, local[start:min(start+64, len(local))])
				if err != nil {
					return err
				}
				for _, ref := range rows {
					resolved[ref.URI] = ref
				}
			}
			packed := make([]packedEvent, 0, len(events))
			for i, event := range events {
				p := packedEvent{Position: event.Position, SourceEvidenceID: event.SourceEvidenceID, SourceRepeated: event.SourceRepeated, Request: event.Request}
				for j, target := range []*stagedRef{&p.Target, &p.Source, &p.Scope} {
					index := indices[i][j]
					if index < 0 {
						continue
					}
					ref, ok := resolved[refs[index].URI]
					if !ok {
						return errors.New("staged identity preparation incomplete")
					}
					bucket, err := m.CanonicalSiteBucket(ref.Site)
					if err != nil {
						return err
					}
					*target = stagedRef{ref.ID, bucket}
					switch j {
					case 0:
						if p.Request.URI == ref.URI {
							p.Request.URI = ""
						}
					case 1:
						if p.Request.Origin == ref.URI {
							p.Request.Origin = ""
						}
					case 2:
						if p.Request.ScopeRoot == ref.URI {
							p.Request.ScopeRoot = ""
						}
					}
				}
				packed = append(packed, p)
			}
			sort.Slice(packed, func(i, j int) bool { return packed[i].Position < packed[j].Position })
			raw, err := json.Marshal(stagedEnvelope{Version: 5, Receipt: receipt, DeliveryBucket: deliveryBucket, Events: packed, LegacyReduction: legacyReduction})
			if err != nil {
				return err
			}
			mutations := []Mutation{{Record: Record{stageReceiptKey(receipt), inputDigest[:]}}}
			if len(packed) > 0 {
				mutations = append(mutations, Mutation{Record: Record{stageKey(receipt), raw}})
				if residentRouting {
					intent, _ := json.Marshal(residentRouteIntent{Version: 1, Receipt: receipt, Bucket: deliveryBucket})
					mutations = append(mutations, Mutation{Record: Record{residentRouteKey(receipt), intent}})
				}
				if err = adjustStageCounts(ctx, buffer, int64(len(packed)), 1); err != nil {
					return err
				}
			}
			if err = buffer.Commit(ctx, mutations); err != nil {
				return err
			}
			if err = buffer.Flush(ctx); err != nil {
				return err
			}
			committed = true
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return []ShardCommit{{Shard: coordinator.Shard, Replayed: replayed}}, nil
}

// LoadStageChunk verifies every identity against its owning shard and restores
// exact wire requests. Missing identities are errors, never permission to treat
// an old target as a newly discovered URL.
func (l *Lab) LoadStageChunk(ctx context.Context, owner Owner, receipt string) ([]StagedEvent, error) {
	return l.loadStageChunk(ctx, owner, receipt, false)
}

func (l *Lab) loadStageChunk(ctx context.Context, owner Owner, receipt string, includeAcknowledged bool) ([]StagedEvent, error) {
	var envelope stagedEnvelope
	var ack [16]byte
	err := l.WithReadView(ctx, owner, func(r Reader) error {
		raw, err := r.Get(ctx, stageKey(receipt))
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &envelope); err != nil {
			return err
		}
		bits, err := r.Get(ctx, append([]byte("stage/ack/"), stageKey(receipt)[len("stage/chunk/"):]...))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(bits) != len(ack) {
			return errors.New("invalid staged acknowledgment bitmap")
		}
		copy(ack[:], bits)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if envelope.Version != 5 || envelope.Receipt != receipt || len(envelope.Events) == 0 || len(envelope.Events) > 128 {
		return nil, errors.New("invalid staged envelope")
	}
	l.manifestMu.Lock()
	m := l.manifest
	m.Owners = append([]Owner(nil), m.Owners...)
	l.manifestMu.Unlock()
	if envelope.DeliveryBucket >= VirtualBuckets {
		return nil, errors.New("invalid delivery bucket")
	}
	coordinator := m.Owners[m.Buckets[envelope.DeliveryBucket]]
	if coordinator != owner {
		return nil, ErrStaleOwner
	}
	cache := map[stagedRef]IdentityRef{}
	load := func(ref stagedRef) (IdentityRef, error) {
		if ref.ID == 0 {
			return IdentityRef{}, nil
		}
		if ref.ID < 0 || ref.Bucket >= VirtualBuckets {
			return IdentityRef{}, errors.New("invalid staged identity")
		}
		if r, ok := cache[ref]; ok {
			return r, nil
		}
		var fixed coldIdentity
		refOwner := m.Owners[m.Buckets[ref.Bucket]]
		err := l.WithReadView(ctx, refOwner, func(r Reader) error {
			if m.Engine == "sqlite" {
				view, ok := r.(*sqliteReadView)
				if !ok {
					return errors.New("normalized SQLite identity reader required")
				}
				err := view.tx.QueryRowContext(ctx, "SELECT u.uri,u.origin,o.site FROM urls u JOIN origins o ON o.origin=u.origin WHERE u.id=?", ref.ID).Scan(&fixed.URI, &fixed.Origin, &fixed.Site)
				if errors.Is(err, sql.ErrNoRows) {
					return ErrNotFound
				}
				return err
			}
			raw, err := r.Get(ctx, identity("url/", ref.ID))
			if err != nil {
				return err
			}
			return json.Unmarshal(raw, &fixed)
		})
		if err != nil {
			return IdentityRef{}, err
		}
		bucket, err := m.CanonicalSiteBucket(fixed.Site)
		if err != nil || bucket != ref.Bucket {
			return IdentityRef{}, errors.New("staged identity ownership changed")
		}
		result := IdentityRef{ref.ID, fixed.URI, fixed.Origin, fixed.Site}
		cache[ref] = result
		return result, nil
	}
	out := make([]StagedEvent, 0, len(envelope.Events))
	seen := [128]bool{}
	for _, p := range envelope.Events {
		if p.Position >= 128 || seen[p.Position] || p.Target.ID == 0 || p.Target.Bucket >= VirtualBuckets {
			return nil, errors.New("invalid staged target or position")
		}
		seen[p.Position] = true
		if !includeAcknowledged && ack[p.Position/8]&(1<<(p.Position%8)) != 0 {
			continue
		}
		target, err := load(p.Target)
		if err != nil {
			return nil, err
		}
		source, err := load(p.Source)
		if err != nil {
			return nil, err
		}
		scope, err := load(p.Scope)
		if err != nil {
			return nil, err
		}
		r := p.Request
		if r.URI == "" {
			r.URI = target.URI
		}
		if r.Origin == "" {
			r.Origin = source.URI
		}
		if r.ScopeRoot == "" {
			r.ScopeRoot = scope.URI
		}
		out = append(out, StagedEvent{p.Position, target, source, scope, p.SourceEvidenceID, p.SourceRepeated, r})
	}
	return out, nil
}
