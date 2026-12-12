package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/iakinsey/delver/protection"
)

type residentMailboxCursor struct {
	Target                     int64
	From, Through              uint64
	Origin, Policy, PayloadSHA string
}
type ResidentMailboxConsumption struct {
	mailbox    *ResidentMailbox
	cursor     residentMailboxCursor
	references []string
	events     []StagedEvent
}
type residentMailboxAck struct {
	Bucket    uint16
	Receipt   string
	Positions []uint8
}

func mailboxRowsDigest(rows []Record) string {
	h := sha256.New()
	for _, row := range rows {
		h.Write(number(uint64(len(row.Key))))
		h.Write(row.Key)
		h.Write(number(uint64(len(row.Value))))
		h.Write(row.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}
func (m *ResidentMailbox) PrepareConsumption(ctx context.Context, hint ResidentMailboxHint, limit int) (*ResidentMailboxConsumption, []DeferredVariant, error) {
	if limit < 1 || limit > 32 {
		return nil, nil, errorsLimit
	}
	m.writer.Lock()
	defer m.writer.Unlock()
	if failure := m.failure.Load(); failure != nil {
		return nil, nil, failure.err
	}
	raw, err := m.engine.Get(ctx, residentMailNodeKey(hint.ID))
	if err != nil {
		return nil, nil, err
	}
	var node residentMailNode
	if err = json.Unmarshal(raw, &node); err != nil {
		return nil, nil, err
	}
	if node.ID != hint.ID || node.Origin != hint.Origin || node.Site != hint.Site {
		return nil, nil, errors.New("mailbox consumption hint differs from owner")
	}
	prefix := residentMailVariantPrefix(hint.ID)
	var after []byte
	if node.Processed > 0 {
		after = append(bytes.Clone(prefix), number(node.Processed-1)...)
	}
	rows, err := m.engine.Scan(ctx, prefix, after, limit)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, errors.New("mailbox has no unprocessed variants")
	}
	plan := &ResidentMailboxConsumption{mailbox: m, cursor: residentMailboxCursor{Target: hint.ID, Origin: hint.Origin, From: node.Processed, Through: node.Processed + uint64(len(rows)), Policy: m.policy.DestinationDigest(), PayloadSHA: mailboxRowsDigest(rows)}}
	var variants []DeferredVariant
	m.lab.manifestMu.Lock()
	mapping := m.lab.manifestViewLocked()
	m.lab.manifestMu.Unlock()
	cache := map[stagedRef]IdentityRef{}
	resolve := func(ref stagedRef, provenance bool) (IdentityRef, error) {
		if ref.ID == 0 {
			return IdentityRef{}, nil
		}
		if ref.ID < 0 || ref.Bucket >= VirtualBuckets {
			return IdentityRef{}, errors.New("invalid mailbox identity")
		}
		if fixed, ok := cache[ref]; ok {
			if err := m.policy.Check(fixed.URI); errors.Is(err, protection.ErrBlocked) && provenance {
				return IdentityRef{}, nil
			} else if err != nil {
				return IdentityRef{}, err
			}
			return fixed, nil
		}
		owner := mapping.Owners[mapping.Buckets[ref.Bucket]]
		var fixed coldIdentity
		err := m.lab.WithReadView(ctx, owner, func(r Reader) error {
			raw, err := r.Get(ctx, identity("url/", ref.ID))
			if err != nil {
				return err
			}
			return json.Unmarshal(raw, &fixed)
		})
		if err != nil {
			return IdentityRef{}, err
		}
		result := IdentityRef{ID: ref.ID, URI: fixed.URI, Origin: fixed.Origin, Site: fixed.Site}
		if err = validateIdentityRef(result); err != nil {
			return IdentityRef{}, err
		}
		bucket, err := mapping.CanonicalSiteBucket(fixed.Site)
		if err != nil || bucket != ref.Bucket {
			return IdentityRef{}, errors.New("mailbox identity moved to another bucket")
		}
		cache[ref] = result
		if err = m.policy.Check(fixed.URI); errors.Is(err, protection.ErrBlocked) && provenance {
			return IdentityRef{}, nil
		} else if err != nil {
			return IdentityRef{}, err
		}
		cache[ref] = result
		plan.references = append(plan.references, fixed.URI)
		return result, nil
	}
	for i, row := range rows {
		if len(row.Key) != len(prefix)+8 || readResidentSequence(row.Key[len(prefix):]) != node.Processed+uint64(i) {
			return nil, nil, errors.New("mailbox variant sequence gap")
		}
		var variant residentMailVariant
		if err = json.Unmarshal(row.Value, &variant); err != nil {
			return nil, nil, err
		}
		if variant.Event.Target.ID != hint.ID || variant.DeliveryBucket >= VirtualBuckets {
			return nil, nil, errors.New("mailbox target/source routing mismatch")
		}
		target, err := resolve(variant.Event.Target, false)
		if err != nil {
			return nil, nil, err
		}
		source, err := resolve(variant.Event.Source, true)
		if err != nil {
			return nil, nil, err
		}
		scope, err := resolve(variant.Event.Scope, true)
		if err != nil {
			return nil, nil, err
		}
		request := variant.Event.Request
		if source.ID == 0 {
			request.Origin = ""
		}
		if scope.ID == 0 {
			request.ScopeRoot = ""
		}
		for _, pair := range [][2]string{{request.URI, target.URI}, {request.Origin, source.URI}, {request.ScopeRoot, scope.URI}} {
			if pair[0] != "" && pair[0] != pair[1] {
				return nil, nil, errors.New("mailbox wire reference differs from exact identity")
			}
		}
		request.URI, request.Origin, request.ScopeRoot = target.URI, source.URI, scope.URI
		sourceID, repeated := variant.Event.SourceEvidenceID, variant.Event.SourceRepeated
		if source.ID == 0 {
			sourceID = 0
			repeated = false
		}
		plan.events = append(plan.events, StagedEvent{Position: variant.Event.Position, Target: target, Source: source, Scope: scope, Request: request, SourceEvidenceID: sourceID, SourceRepeated: repeated})
		variants = append(variants, variant.DeferredVariant)
	}

	if plan.cursor.Through > node.Count {
		return nil, nil, errors.New("mailbox variant count exceeds header")
	}
	return plan, variants, nil
}

// Called only inside the shard's journal transaction, under this mailbox's
// writer and current protection fence. No input position disappears unless the
// URL effect and source acknowledgment outbox become durable in the SAME commit.
func (m *ResidentMailbox) consumptionMutations(ctx context.Context, operation string, plan *ResidentMailboxConsumption) ([]Mutation, *residentMailOrigin, error) {
	if plan.mailbox != m {
		return nil, nil, errors.New("mailbox handoff belongs to another owner")
	}
	if plan.cursor.Policy != m.policy.DestinationDigest() {
		return nil, nil, protection.ErrChanged
	}
	c := plan.cursor
	raw, err := m.engine.Get(ctx, residentMailNodeKey(c.Target))
	if err != nil {
		return nil, nil, err
	}
	var node residentMailNode
	if err = json.Unmarshal(raw, &node); err != nil {
		return nil, nil, err
	}
	if node.Processed != c.From || node.Count < c.Through || c.Through <= c.From || c.Through-c.From > 32 {
		return nil, nil, ErrReadChanged
	}
	prefix := residentMailVariantPrefix(c.Target)
	var after []byte
	if c.From > 0 {
		after = append(bytes.Clone(prefix), number(c.From-1)...)
	}
	rows, err := m.engine.Scan(ctx, prefix, after, int(c.Through-c.From))
	if err != nil {
		return nil, nil, err
	}
	if len(rows) != int(c.Through-c.From) || mailboxRowsDigest(rows) != c.PayloadSHA {
		return nil, nil, ErrReadChanged
	}
	raw, err = m.engine.Get(ctx, residentMailOriginKey(c.Origin))
	if err != nil {
		return nil, nil, err
	}
	var origin residentMailOrigin
	if err = json.Unmarshal(raw, &origin); err != nil {
		return nil, nil, err
	}
	if node.Origin != c.Origin || node.Site != origin.Site || node.ID != c.Target || origin.Count == 0 {
		return nil, nil, errors.New("mailbox handoff differs from owning origin")
	}
	var changes []Mutation
	acks := map[string]*residentMailboxAck{}
	for _, row := range rows {
		var v residentMailVariant
		if err = json.Unmarshal(row.Value, &v); err != nil {
			return nil, nil, err
		}
		key := fmt.Sprintf("%04x/%s", v.DeliveryBucket, familyHash([]byte(v.Receipt)))
		ack := acks[key]
		if ack == nil {
			ack = &residentMailboxAck{Bucket: v.DeliveryBucket, Receipt: v.Receipt}
			acks[key] = ack
		}
		ack.Positions = append(ack.Positions, v.Event.Position)
		changes = append(changes, Mutation{Record: Record{Key: row.Key}, Delete: true})
	}
	node.Processed = c.Through
	origin.Version++
	if origin.Version == 0 {
		return nil, nil, errors.New("mailbox origin version exhausted")
	}
	if node.Processed == node.Count {
		links, err := m.removeConsumedNode(ctx, &origin, node)
		if err != nil {
			return nil, nil, err
		}
		changes = append(changes, links...)
	} else {
		encoded, _ := json.Marshal(node)
		changes = append(changes, Mutation{Record: Record{residentMailNodeKey(node.ID), encoded}})
		if node.Next != 0 {
			origin.Seek = node.Next
		} else {
			origin.Seek = origin.Head
		}
	}

	if origin.Count == 0 {
		changes = append(changes, Mutation{Record: Record{Key: residentMailOriginKey(origin.Origin)}, Delete: true})
	} else {
		encoded, _ := json.Marshal(origin)
		changes = append(changes, Mutation{Record: Record{residentMailOriginKey(origin.Origin), encoded}})
	}
	keys := make([]string, 0, len(acks))
	for key := range acks {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		encoded, _ := json.Marshal(acks[key])
		outbox := []byte("resident/mailbox/ack/" + familyHash([]byte(operation)) + "/" + key)
		changes = append(changes, Mutation{Record: Record{outbox, encoded}})
	}
	return changes, &origin, nil
}
func (m *ResidentMailbox) publishConsumed(origin residentMailOrigin) {
	if origin.Count != 0 {
		m.remember(origin)
		return
	}
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	delete(m.cache, origin.Origin)
	for i, key := range m.ring {
		if key == origin.Origin {
			m.ring = append(m.ring[:i], m.ring[i+1:]...)
			if i < m.cursor {
				m.cursor--
			}
			break
		}
	}
	if len(m.ring) == 0 {
		m.cursor = 0
	} else {
		m.cursor %= len(m.ring)
	}
}

// Source acknowledgments route through stable virtual buckets. A source move or
// a crash after its commit cannot lose the destination effect; retry uses the
// existing idempotent staged-acknowledgment protocol before removing the outbox.
func (m *ResidentMailbox) FlushAcknowledgments(ctx context.Context, limit int) (int, error) {
	m.acknowledgments.Lock()
	defer m.acknowledgments.Unlock()
	if limit < 1 || limit > 128 {
		return 0, errorsLimit
	}
	rows, err := m.engine.Scan(ctx, []byte("resident/mailbox/ack/"), nil, limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, row := range rows {
		var ack residentMailboxAck
		if err = json.Unmarshal(row.Value, &ack); err != nil {
			return done, err
		}
		if ack.Bucket >= VirtualBuckets {
			return done, errors.New("invalid source acknowledgment bucket")
		}
		m.lab.manifestMu.Lock()
		mapping := m.lab.manifestViewLocked()
		owner := mapping.Owners[mapping.Buckets[ack.Bucket]]
		m.lab.manifestMu.Unlock()
		if _, err = m.lab.acknowledgeStaged(ctx, owner, ack.Receipt, "resident-mailbox/"+familyHash(row.Key), ack.Positions); err != nil {
			return done, err
		}
		if err = m.engine.Commit(ctx, []Mutation{{Record: Record{Key: row.Key}, Delete: true}}); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

// RetryCommittedConsumption recovers the original intent after process restart.
// Variants may already be gone; the committed operation receipt and journal,
// rather than a newly prepared effect against newer state, define this replay.
func (m *ResidentMailbox) RetryCommittedConsumption(ctx context.Context, r *ResidentShard, operation string) (uint64, error) {
	raw, err := m.engine.Get(ctx, []byte("resident/receipt/"+familyHash([]byte(operation))))
	if err != nil {
		return 0, err
	}
	if len(raw) != 40 {
		return 0, errors.New("invalid mailbox operation receipt")
	}
	sequence := readResidentSequence(raw[:8])
	event, err := m.engine.Get(ctx, residentJournalKey(sequence))
	if err != nil {
		return 0, err
	}
	entry, err := decodeResidentJournal(event)
	if err != nil {
		return 0, err
	}
	if entry.Sequence != sequence || entry.Consumption == nil || len(entry.Changes) != 1 {
		return 0, errors.New("operation is not a mailbox handoff")
	}
	c := entry.Changes[0]
	refs := []string{c.Row.URI}
	if c.Candidate != nil {
		refs = append(refs, c.Candidate.Request.Origin, c.Candidate.Request.ScopeRoot)
	}
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		if err = m.policy.Check(ref); err != nil {
			return 0, err
		}
	}
	plan := &ResidentMailboxConsumption{mailbox: m, cursor: *entry.Consumption, references: refs}
	return r.ApplyFromMailbox(ctx, operation, c, plan)
}
