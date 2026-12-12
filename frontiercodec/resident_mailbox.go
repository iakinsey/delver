package frontiercodec

// ResidentMailbox is a URL-owned staging primitive. It keeps one ready head per
// origin, rather than walking delivery chunks or retained URL history. Source
// chunks remain authoritative during this experimental copy: Copy acknowledges
// neither admission nor the upstream delivery. Atomic admission/outbox cutover
// must be integrated before activating it as a worker resource.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/iakinsey/delver/protection"
)

type residentMailOrigin struct {
	Origin, Site string
	Head, Tail   int64
	Seek         int64
	Count        uint64
	Version      uint64
}
type residentMailNode struct {
	DeferredHead
	Previous, Next int64
	Processed      uint64
}
type residentMailVariant struct {
	DeferredVariant
	DeliveryBucket uint16 `json:"delivery_bucket"`
}

type residentMailCached struct {
	origin residentMailOrigin
	parked uint64
}
type ResidentMailboxHint struct {
	ID           int64
	Origin, Site string
	Version      uint64
}
type ResidentMailbox struct {
	acknowledgments sync.Mutex
	writer          sync.Mutex // this physical mailbox; never held by Peek
	cacheMu         sync.Mutex
	lab             *Lab
	owner           Owner
	engine          Engine
	policy          *protection.Policy
	manifest        Manifest
	cache           map[string]*residentMailCached
	ring            []string
	cursor, limit   int
	after           []byte
	failure         atomic.Pointer[workerStorageFailure]
}

func residentMailOriginKey(origin string) []byte {
	return []byte("resident/mailbox/origin/" + familyHash([]byte(origin)))
}
func residentMailNodeKey(id int64) []byte       { return identity("resident/mailbox/node/", id) }
func residentMailVariantPrefix(id int64) []byte { return identity("resident/mailbox/variant/", id) }
func OpenResidentMailbox(ctx context.Context, l *Lab, owner Owner, p *protection.Policy, totalHeads int) (*ResidentMailbox, error) {
	if l == nil || p == nil || totalHeads < 1 {
		return nil, errors.New("physical owner, protection and bounded head budget required")
	}
	e, err := l.ResidentOwner(owner)
	if err != nil {
		return nil, err
	}
	l.manifestMu.Lock()
	manifest := l.manifest
	manifest.Owners = append([]Owner(nil), manifest.Owners...)
	l.manifestMu.Unlock()
	if totalHeads < len(manifest.Owners) || totalHeads%len(manifest.Owners) != 0 {
		return nil, errors.New("shared mailbox head budget must divide physical owners")
	}
	m := &ResidentMailbox{lab: l, owner: owner, engine: e, policy: p, manifest: manifest, cache: map[string]*residentMailCached{}, limit: max(1, totalHeads/len(manifest.Owners))}
	if err = m.Reconcile(ctx); err != nil {
		return nil, err
	}
	return m, nil
}
func (m *ResidentMailbox) remember(origin residentMailOrigin) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if prior := m.cache[origin.Origin]; prior != nil {
		if prior.origin.Version <= origin.Version {
			prior.origin = origin
		}
		return
	}
	if len(m.cache) >= m.limit {
		return
	}
	m.cache[origin.Origin] = &residentMailCached{origin: origin}
	m.ring = append(m.ring, origin.Origin)
}

// Reconcile reads at most128 active-origin records. No URL or delivery history
// is scanned. Cache eviction changes no durable membership or traversal state.
func (m *ResidentMailbox) Reconcile(ctx context.Context) error {
	m.writer.Lock()
	defer m.writer.Unlock()
	if err := validateResidentOwner(m.engine); err != nil {
		return err
	}
	if failure := m.failure.Load(); failure != nil {
		return failure.err
	}
	rows, err := m.engine.Scan(ctx, []byte("resident/mailbox/origin/"), m.after, min(128, m.limit))
	if err != nil {
		return err
	}
	for _, row := range rows {
		var origin residentMailOrigin
		if err = json.Unmarshal(row.Value, &origin); err != nil {
			return err
		}
		if !bytes.Equal(row.Key, residentMailOriginKey(origin.Origin)) || origin.Head <= 0 || origin.Count == 0 {
			return errors.New("invalid mailbox ready origin")
		}
		m.cacheMu.Lock()
		if len(m.cache) >= m.limit && m.cache[origin.Origin] == nil && len(m.ring) > 0 {
			at := m.cursor % len(m.ring)
			delete(m.cache, m.ring[at])
			m.ring = append(m.ring[:at], m.ring[at+1:]...)
			if len(m.ring) > 0 {
				m.cursor %= len(m.ring)
			} else {
				m.cursor = 0
			}
		}
		m.cacheMu.Unlock()
		m.remember(origin)
		m.after = bytes.Clone(row.Key)
	}
	if len(rows) < min(128, m.limit) {
		m.after = nil
	}
	return nil
}
func (m *ResidentMailbox) Peek(epoch uint64, limit int, admit func(string) bool) ([]ResidentMailboxHint, error) {
	if failure := m.failure.Load(); failure != nil {
		return nil, failure.err
	}
	if limit < 1 || limit > 128 || admit == nil {
		return nil, errorsLimit
	}
	if err := validateResidentOwner(m.engine); err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	var out []ResidentMailboxHint
	n := min(128, len(m.ring))
	for i := 0; i < n && len(out) < limit; i++ {
		if m.cursor >= len(m.ring) {
			m.cursor = 0
		}
		key := m.ring[m.cursor]
		m.cursor++
		cached := m.cache[key]
		if cached == nil {
			continue
		}
		if cached.parked == epoch && epoch != 0 {
			continue
		}
		if !admit(key) {
			cached.parked = epoch
			continue
		}
		o := cached.origin
		id := o.Seek
		if id == 0 {
			id = o.Head
		}
		out = append(out, ResidentMailboxHint{ID: id, Origin: o.Origin, Site: o.Site, Version: o.Version})
	}
	return out, nil
}

// Copy uses the existing exact identity catalog. Every original position and
// source is retained as a compact variant; no global staging dedup index exists.
// Each distinct URL joins its origin FIFO once. Equal URLs add variants instead
// of another ready node. Replay, variants, links and counts share one commit.
func (m *ResidentMailbox) Copy(ctx context.Context, operation, receipt string, deliveryBucket uint16, events []StagedEvent) error {
	if operation == "" || receipt == "" || len(events) < 1 || len(events) > 20 || deliveryBucket >= VirtualBuckets {
		return errors.New("bounded mailbox operation and source receipt required")
	}
	m.writer.Lock()
	defer m.writer.Unlock()
	if failure := m.failure.Load(); failure != nil {
		return failure.err
	}
	if err := validateResidentOwner(m.engine); err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		Receipt        string
		DeliveryBucket uint16
		Events         []StagedEvent
	}{receipt, deliveryBucket, events})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload)
	key := []byte("resident/mailbox/receipt/" + familyHash([]byte(operation)))
	if old, err := m.engine.Get(ctx, key); err == nil {
		if !bytes.Equal(old, digest[:]) {
			return errors.New("mailbox replay changed original positions")
		}
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	var refs []string
	seen := [128]bool{}
	for _, event := range events {
		if event.Position >= 128 || seen[event.Position] || event.Request.URI != event.Target.URI || event.Request.Origin != event.Source.URI || event.Request.ScopeRoot != event.Scope.URI {
			return errors.New("invalid mailbox source position/target")
		}
		seen[event.Position] = true
		owner, err := m.manifest.RouteCanonicalSite(event.Target.Site)
		if err != nil || owner != m.owner {
			return ErrStaleOwner
		}
		for _, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
			if ref.URI == "" {
				continue
			}
			if err = validateIdentityRef(ref); err != nil {
				return err
			}
			route, err := m.manifest.RouteCanonicalSite(ref.Site)
			if err != nil {
				return err
			}
			err = m.lab.WithReadView(ctx, route, func(r Reader) error {
				found, _, err := lookupCanonicalIdentity(ctx, r, ref.URI)
				if err != nil {
					return err
				}
				if found != ref {
					return errors.New("mailbox identity differs from exact catalog")
				}
				return nil
			})
			if err != nil {
				return err
			}
			refs = append(refs, ref.URI)
		}
	}
	policyDigest := m.policy.DestinationDigest()
	updates := map[string]residentMailOrigin{}
	err = m.policy.GuardMany(refs, func() error {
		return m.policy.GuardDestinationDigest(policyDigest, func() error {
			buffer := newBufferedEngine(m.engine)
			for _, event := range events {
				positionKey := residentCopiedKey(deliveryBucket, receipt, event.Position)
				eventRaw, _ := json.Marshal(event)
				eventDigest := sha256.Sum256(eventRaw)
				if previous, check := buffer.Get(ctx, positionKey); check == nil {
					if (len(previous) != 32 && len(previous) != 72) || !bytes.Equal(previous[:32], eventDigest[:]) {
						return errors.New("mailbox source position changed across copy operations")
					}
					continue
				} else if !errors.Is(check, ErrNotFound) {
					return check
				}

				id := event.Target.ID
				var node residentMailNode
				old, err := buffer.Get(ctx, residentMailNodeKey(id))
				fresh := errors.Is(err, ErrNotFound)
				if err == nil {
					if err = json.Unmarshal(old, &node); err != nil {
						return err
					}
					if node.ID != id || node.Origin != event.Target.Origin || node.Site != event.Target.Site {
						return errors.New("mailbox node identity mismatch")
					}
				} else if !fresh {
					return err
				} else {
					node.DeferredHead = DeferredHead{ID: id, Origin: event.Target.Origin, Site: event.Target.Site}
				}
				originKey := residentMailOriginKey(node.Origin)
				var origin residentMailOrigin
				raw, err := buffer.Get(ctx, originKey)
				if err == nil {
					if err = json.Unmarshal(raw, &origin); err != nil {
						return err
					}
					if origin.Origin != node.Origin || origin.Site != node.Site {
						return errors.New("mailbox origin identity collision")
					}
				} else if !errors.Is(err, ErrNotFound) {
					return err
				} else {
					if !fresh {
						return errors.New("mailbox node has no origin queue")
					}
					origin = residentMailOrigin{Origin: node.Origin, Site: node.Site}
				}
				if fresh {
					node.Previous = origin.Tail
					if origin.Tail != 0 {
						raw, err = buffer.Get(ctx, residentMailNodeKey(origin.Tail))
						if err != nil {
							return err
						}
						var tail residentMailNode
						if err = json.Unmarshal(raw, &tail); err != nil {
							return err
						}
						if tail.Next != 0 || tail.Origin != node.Origin {
							return errors.New("mailbox tail linkage invalid")
						}
						tail.Next = id
						encoded, _ := json.Marshal(tail)
						if err = buffer.Commit(ctx, []Mutation{{Record: Record{residentMailNodeKey(tail.ID), encoded}}}); err != nil {
							return err
						}
					} else {
						origin.Head = id
					}
					origin.Tail = id
					origin.Count++
					if origin.Seek == 0 {
						origin.Seek = origin.Head
					}
				}
				packed := packedEvent{Position: event.Position, SourceEvidenceID: event.SourceEvidenceID, SourceRepeated: event.SourceRepeated, Request: event.Request}
				for i, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
					if ref.URI == "" {
						continue
					}
					bucket, err := m.manifest.CanonicalSiteBucket(ref.Site)
					if err != nil {
						return err
					}
					switch i {
					case 0:
						packed.Target = stagedRef{ref.ID, bucket}
						packed.Request.URI = ""
					case 1:
						packed.Source = stagedRef{ref.ID, bucket}
						if packed.Request.Origin == ref.URI {
							packed.Request.Origin = ""
						}
					case 2:
						packed.Scope = stagedRef{ref.ID, bucket}
						if packed.Request.ScopeRoot == ref.URI {
							packed.Request.ScopeRoot = ""
						}
					}
				}
				ordinal := node.Count
				if err = addDeferredSummary(&node.DeferredHead, event.Request, policyDigest); err != nil {
					return err
				}
				origin.Version++
				if origin.Version == 0 {
					return errors.New("mailbox origin version exhausted")
				}
				encoded, _ := json.Marshal(node)
				variant, _ := json.Marshal(residentMailVariant{DeferredVariant: DeferredVariant{Receipt: receipt, Event: packed}, DeliveryBucket: deliveryBucket})
				meta, _ := json.Marshal(origin)
				core := residentCopyCoreDigest(event)
				receiptValue := append(append(bytes.Clone(eventDigest[:]), number(uint64(event.Target.ID))...), core[:]...)
				changes := []Mutation{{Record: Record{positionKey, receiptValue}}, {Record: Record{residentMailNodeKey(id), encoded}}, {Record: Record{append(residentMailVariantPrefix(id), number(ordinal)...), variant}}, {Record: Record{originKey, meta}}}
				if err = buffer.Commit(ctx, changes); err != nil {
					return err
				}
				updates[origin.Origin] = origin
			}
			if err = buffer.Commit(ctx, []Mutation{{Record: Record{key, digest[:]}}}); err != nil {
				return err
			}
			if len(buffer.writes) > 128 {
				return fmt.Errorf("mailbox copy exceeds128 mutations")
			}
			if err = buffer.Flush(ctx); err != nil {
				m.failure.Store(&workerStorageFailure{err: err})
				return err
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	for _, origin := range updates {
		m.remember(origin)
	}
	return nil
}
func (m *ResidentMailbox) Page(ctx context.Context, hint ResidentMailboxHint, after []byte, limit int) ([]DeferredVariant, []byte, error) {
	if limit < 1 || limit > 128 {
		return nil, nil, errorsLimit
	}
	if err := validateResidentOwner(m.engine); err != nil {
		return nil, nil, err
	}
	raw, err := m.engine.Get(ctx, identity("url/", hint.ID))
	if err != nil {
		return nil, nil, err
	}
	var target coldIdentity
	if err = json.Unmarshal(raw, &target); err != nil {
		return nil, nil, err
	}
	if target.Origin != hint.Origin || target.Site != hint.Site {
		return nil, nil, errors.New("mailbox hint differs from exact identity")
	}
	if err := m.policy.Check(target.URI); err != nil {
		return nil, nil, err
	}
	prefix := residentMailVariantPrefix(hint.ID)
	if len(after) > 0 && (!bytes.HasPrefix(after, prefix) || len(after) != len(prefix)+8) {
		return nil, nil, errors.New("mailbox seek cursor belongs to another URL")
	}
	rows, err := m.engine.Scan(ctx, prefix, after, limit)
	if err != nil {
		return nil, nil, err
	}
	var result []DeferredVariant
	var cursor []byte
	for _, row := range rows {
		if len(row.Key) != len(prefix)+8 {
			return nil, nil, errors.New("invalid mailbox variant key")
		}
		var variant DeferredVariant
		if err = json.Unmarshal(row.Value, &variant); err != nil {
			return nil, nil, err
		}
		if variant.Event.Target.ID != hint.ID {
			return nil, nil, errors.New("mailbox variant identity mismatch")
		}
		result = append(result, variant)
		cursor = bytes.Clone(row.Key)
	}
	return result, cursor, nil
}
