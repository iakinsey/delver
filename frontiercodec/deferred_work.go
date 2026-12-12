package frontiercodec

// This is the isolated deferred-work model's migration kernel. It is not
// enabled by WorkerStore. Source chunks remain authoritative until integration
// supplies a verified cutover: a successful copy is not an admission or ack.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

type DeferredHead struct {
	ID        int64  `json:"id"`
	Origin    string `json:"origin"`
	Site      string `json:"site"`
	Count     uint64 `json:"count"`
	BestDepth int    `json:"best_depth"`
	BestHops  int    `json:"best_hops"`
	Standard  bool   `json:"standard"`
	Policy    string `json:"policy"`
}

// Each distinct delivery position is retained, including identical requests.
// Reduction is an effect decision made against current URL state, never a
// comparison of payload hashes. In particular, source provenance is not lost.
type DeferredVariant struct {
	Receipt string      `json:"receipt"`
	Event   packedEvent `json:"event"`
}

type DeferredCopy struct {
	Events, NewURLs int
	Replayed        bool
}

func deferredVariantPrefix(id int64) []byte { return identity("deferred/variant/", id) }
func deferredVariantKey(id int64, ordinal uint64) []byte {
	return append(deferredVariantPrefix(id), number(ordinal)...)
}
func deferredOriginKey(h DeferredHead) []byte {
	sum := sha256.Sum256([]byte(h.Origin))
	return append(append([]byte("deferred/origin/"), sum[:]...), number(uint64(h.ID))...)
}
func deferredPartKey(receipt string, shard, part int) []byte {
	h := sha256.New()
	h.Write([]byte(receipt))
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(shard))
	binary.BigEndian.PutUint64(b[8:], uint64(part))
	h.Write(b[:])
	return []byte("deferred/copy/" + hex.EncodeToString(h.Sum(nil)))
}

// CopyDeferredChunk transfers a bounded legacy chunk into URL-owned work.
// Independent destination shards commit independently. Every part's replay
// receipt commits with its variants, head counts, and origin index. The original
// chunk is deliberately retained, so interrupted copies cannot lose deliveries.
func (l *Lab) CopyDeferredChunk(ctx context.Context, source Owner, receipt string, policy *protection.Policy) (DeferredCopy, error) {
	var result DeferredCopy
	if policy == nil || receipt == "" {
		return result, errors.New("deferred copy requires policy and receipt")
	}
	unlock := l.lockOperation("deferred-copy/" + receipt)
	defer unlock()
	events, err := l.LoadStageChunk(ctx, source, receipt)
	if err != nil {
		return result, err
	}
	l.manifestMu.Lock()
	m := l.manifestViewLocked()
	l.manifestMu.Unlock()
	if m.Engine == "sqlite" {
		return result, errors.New("deferred prototype requires key-value shards")
	}
	groups := make([][]StagedEvent, len(m.Owners))
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		owner, err := m.RouteCanonicalSite(event.Target.Site)
		if err != nil {
			return result, err
		}
		groups[owner.Shard] = append(groups[owner.Shard], event)
	}
	policyDigest := policy.DestinationDigest()
	result.Replayed = true
	for shard, group := range groups {
		// Four records per event in the worst case, plus one replay receipt.
		for start := 0; start < len(group); start += 24 {
			part := group[start:min(start+24, len(group))]
			raw, err := json.Marshal(part)
			if err != nil {
				return result, err
			}
			digest := sha256.Sum256(raw)
			key := deferredPartKey(receipt, shard, start/24)
			refs := make([]string, 0, len(part)*3)
			for _, event := range part {
				refs = append(refs, event.Target.URI, event.Source.URI, event.Scope.URI)
			}
			err = policy.GuardMany(refs, func() error {
				return policy.GuardDestinationDigest(policyDigest, func() error {
					return l.WithURLMutation(m.Owners[shard], func(e Engine) error {
						previous, err := e.Get(ctx, key)
						if err == nil {
							if !bytes.Equal(previous, digest[:]) {
								return errors.New("deferred copy replay changed")
							}
							return nil
						}
						if !errors.Is(err, ErrNotFound) {
							return err
						}
						b := newBufferedEngine(e)
						created := 0
						for _, event := range part {
							if err := ctx.Err(); err != nil {
								return err
							}
							if event.Target.ID <= 0 {
								return errors.New("deferred target requires durable identity")
							}
							fixedRaw, err := b.Get(ctx, identity("url/", event.Target.ID))
							if err != nil {
								return err
							}
							var fixed coldIdentity
							if err = json.Unmarshal(fixedRaw, &fixed); err != nil {
								return err
							}
							if fixed.URI != event.Target.URI || fixed.Site != event.Target.Site || fixed.Origin != event.Target.Origin {
								return errors.New("deferred identity ownership mismatch")
							}
							headKey := identity("deferred/head/", event.Target.ID)
							head := DeferredHead{ID: event.Target.ID, Origin: event.Target.Origin, Site: event.Target.Site}
							old, err := b.Get(ctx, headKey)
							if err == nil {
								if err = json.Unmarshal(old, &head); err != nil {
									return err
								}
								if head.ID != event.Target.ID || head.Origin != fixed.Origin || head.Site != fixed.Site {
									return errors.New("deferred head identity mismatch")
								}
							} else if !errors.Is(err, ErrNotFound) {
								return err
							} else {
								created++
							}
							if head.Count == math.MaxUint64 {
								return errors.New("deferred variant ordinal exhausted")
							}
							packed := packedEvent{Position: event.Position, SourceEvidenceID: event.SourceEvidenceID, SourceRepeated: event.SourceRepeated, Request: event.Request}
							for j, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
								if ref.URI == "" {
									continue
								}
								bucket, err := m.CanonicalSiteBucket(ref.Site)
								if err != nil {
									return err
								}
								value := stagedRef{ID: ref.ID, Bucket: bucket}
								switch j {
								case 0:
									packed.Target = value
									if packed.Request.URI == ref.URI {
										packed.Request.URI = ""
									}
								case 1:
									packed.Source = value
									if packed.Request.Origin == ref.URI {
										packed.Request.Origin = ""
									}
								case 2:
									packed.Scope = value
									if packed.Request.ScopeRoot == ref.URI {
										packed.Request.ScopeRoot = ""
									}
								}
							}
							value, err := json.Marshal(DeferredVariant{Receipt: receipt, Event: packed})
							if err != nil {
								return err
							}
							variantKey := deferredVariantKey(head.ID, head.Count)
							if err = addDeferredSummary(&head, event.Request, policyDigest); err != nil {
								return err
							}
							encoded, err := json.Marshal(head)
							if err != nil {
								return err
							}
							if err = b.Commit(ctx, []Mutation{{Record: Record{headKey, encoded}}, {Record: Record{variantKey, value}}, {Record: Record{deferredOriginKey(head), number(uint64(head.ID))}}}); err != nil {
								return err
							}
						}
						if err = b.Commit(ctx, []Mutation{{Record: Record{key, digest[:]}}}); err != nil {
							return err
						}
						if len(b.writes) > 127 {
							return ErrCheckedMutationLimit
						}
						if err = b.Flush(ctx); err != nil {
							return err
						}
						result.NewURLs += created
						result.Replayed = false
						return nil
					})
				})
			})
			if err != nil {
				return result, err
			}
			result.Events += len(part)
		}
	}
	return result, nil
}

// DeferredVariants visits only one URL's outstanding variants. Retained URL
// history and other receipt chunks are not traversed. The caller keeps the
// source identity and protection checks; this method is not dispatch authority.
func (l *Lab) DeferredVariants(ctx context.Context, owner Owner, id int64, after []byte, limit int) ([]DeferredVariant, []byte, error) {
	if id <= 0 || limit < 1 || limit > 128 {
		return nil, nil, errors.New("bounded deferred URL read required")
	}
	prefix := deferredVariantPrefix(id)
	if len(after) > 0 && (!bytes.HasPrefix(after, prefix) || len(after) != len(prefix)+8) {
		return nil, nil, errors.New("invalid deferred seek cursor")
	}
	var rows []Record
	err := l.WithReadView(ctx, owner, func(r Reader) error { var e error; rows, e = r.Scan(ctx, prefix, after, limit); return e })
	if err != nil {
		return nil, nil, err
	}
	out := make([]DeferredVariant, len(rows))
	var cursor []byte
	for i, row := range rows {
		if len(row.Key) != len(prefix)+8 {
			return nil, nil, errors.New("invalid deferred variant key")
		}
		if err = json.Unmarshal(row.Value, &out[i]); err != nil {
			return nil, nil, err
		}
		if out[i].Event.Target.ID != id {
			return nil, nil, errors.New("deferred variant identity mismatch")
		}
		cursor = append(cursor[:0], row.Key...)
	}
	return out, cursor, nil
}

// A positive result summarizes an exact no-op for every retained variant. A
// changed policy or one nonstandard/better-path variant forces ordinary replay.
// The owner must still validate trap eligibility and fence the eventual write.
func (h DeferredHead) NeutralFor(c CandidateRecord, exclusionPolicy, policyDigest string) bool {
	if h.ID != c.ID || h.Count == 0 || !h.Standard || h.Policy == "" || h.Policy != policyDigest || c.TrapExcluded {
		return false
	}
	return frontiermodel.StateNeutralDiscovery(c.Candidate, message.FetcherRequest{Depth: h.BestDepth, Hops: h.BestHops}, exclusionPolicy)
}
func standardDeferredDiscovery(r message.FetcherRequest) bool {
	return r.Depth >= 0 && r.Hops >= 0 && r.Attempt == 0 && r.RequestID == "" && r.FrontierGeneration == "" && r.QueuedAt == 0 && r.Host == "" && r.Protocol == ""
}

func addDeferredSummary(h *DeferredHead, r message.FetcherRequest, digest string) error {
	if h.Count == math.MaxUint64 {
		return errors.New("deferred variant ordinal exhausted")
	}
	if h.Count == 0 {
		h.Standard = true
		h.Policy = digest
		h.BestDepth = r.Depth
		h.BestHops = r.Hops
	} else if h.Policy != digest {
		h.Policy = ""
	}
	if r.BetterTraversalThan(message.FetcherRequest{Depth: h.BestDepth, Hops: h.BestHops}) {
		h.BestDepth = r.Depth
		h.BestHops = r.Hops
	}
	h.Standard = h.Standard && standardDeferredDiscovery(r)
	h.Count++
	return nil
}
