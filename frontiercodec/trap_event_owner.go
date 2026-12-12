package frontiercodec

// Mutable family ownership is separate from URL scheduling. Preparation creates
// a private next state and small durable event; only a successful outer commit
// publishes it to the bounded resident catalog. No event is acknowledged first
// and reconciled against a different, later family state.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/site"
	"slices"
	"sync"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

type trapLogHeader struct {
	Version              int `json:"version"`
	Sequence, Checkpoint uint64
	Retired              uint64 `json:",omitempty"`
	CheckpointDigest     string
	ID                   string
	Signature            []uint64
}
type trapLogCheckpoint struct {
	Version  int
	Sequence uint64
	Family   trap.Family
}
type trapLogEvent struct {
	Version     int
	Sequence    uint64
	Observation trap.Observation
	Settings    trap.Settings
}

func trapLogKey(key, kind string) []byte { return []byte(familyPrefix(key) + "trap-log/" + kind) }
func trapLogEventKey(key string, sequence uint64) []byte {
	return append(trapLogKey(key, "event/"), number(sequence)...)
}

// The reducer mutates its arguments. Copy only the containers it can change;
// other sites' immutable vectors and the structure signature can be shared.
func trapFamilyNext(f trap.Family, site string) trap.Family {
	f.Patterns = slices.Clone(f.Patterns)
	f.URLs = slices.Clone(f.URLs)
	f.Destinations = slices.Clone(f.Destinations)
	f.Observations = slices.Clone(f.Observations)
	m := make(map[string][]uint64, len(f.SitePatterns))
	for key, value := range f.SitePatterns {
		m[key] = value
	}
	if v, ok := m[site]; ok {
		m[site] = slices.Clone(v)
	}
	f.SitePatterns = m
	return f
}

func (s FamilyParts) loadTrapLog(ctx context.Context, key string, h familyHeader) (trap.Family, error) {
	var empty trap.Family
	log := h.TrapLog
	if log == nil || log.Version != 1 || log.ID == "" || len(log.Signature) != 64 || log.Checkpoint > log.Sequence || log.Retired > log.Checkpoint || log.Sequence-log.Checkpoint > 1000 {
		return empty, errors.New("invalid compact trap log header")
	}
	raw, err := s.Engine.Get(ctx, trapLogKey(key, "checkpoint"))
	if err != nil {
		return empty, err
	}
	var checkpoint trapLogCheckpoint
	if err = json.Unmarshal(raw, &checkpoint); err != nil {
		return empty, err
	}
	if checkpoint.Version != 1 || checkpoint.Sequence != log.Checkpoint || checkpoint.Family.ID != log.ID || !equalU64(checkpoint.Family.Signature, log.Signature) {
		return empty, errors.New("trap log checkpoint differs from header")
	}
	f := checkpoint.Family
	sequence := log.Checkpoint
	digest := log.CheckpointDigest
	after := trapLogEventKey(key, sequence)
	for sequence < log.Sequence {
		rows, err := s.Engine.Scan(ctx, trapLogKey(key, "event/"), after, min(128, int(log.Sequence-sequence)))
		if err != nil {
			return empty, err
		}
		if len(rows) == 0 {
			return empty, errors.New("compact trap event missing")
		}
		for _, row := range rows {
			var event trapLogEvent
			if err = json.Unmarshal(row.Value, &event); err != nil {
				return empty, err
			}
			if event.Version != 1 || event.Sequence != sequence+1 || !bytes.Equal(row.Key, trapLogEventKey(key, event.Sequence)) {
				return empty, errors.New("compact trap log sequence mismatch")
			}
			if err = event.Settings.Validate(); err != nil {
				return empty, err
			}
			f = trap.AdvanceFamily(f, event.Observation, &event.Settings).Family
			digest = familyHash(append([]byte(digest), row.Value...))
			sequence = event.Sequence
			after = row.Key
		}
	}
	if digest != h.Digest {
		return empty, errors.New("compact trap log digest mismatch")
	}
	return f, nil
}
func equalU64(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if v != b[i] {
			return false
		}
	}
	return true
}

type residentTrapCached struct {
	family trap.Family
	digest string
	owner  Owner
	charge int64
	tick   uint64
}
type residentTrapOwners struct {
	lab    *Lab
	mu     sync.Mutex // RAM bookkeeping only; never held during storage operations
	cache  map[string]residentTrapCached
	closed bool
	tick   uint64
	pool   *ResidentMemory
}
type preparedTrapLease struct {
	catalog *residentTrapOwners
	key     string
	owner   Owner
	next    trap.Family
	header  familyHeader
	unlock  func()
	staged  bool
}

func (c *residentTrapOwners) evictFor(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.pool.Used() > c.pool.Capacity()-n && len(c.cache) > 0 {
		c.evictOldestLocked()
	}
}
func (c *residentTrapOwners) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for key, cached := range c.cache {
		delete(c.cache, key)
		c.pool.release(cached.charge)
	}
}
func (c *residentTrapOwners) evictOldestLocked() {
	var key string
	var oldest uint64 = ^uint64(0)
	for k, v := range c.cache {
		if v.tick < oldest {
			key, oldest = k, v.tick
		}
	}
	if key != "" {
		v := c.cache[key]
		delete(c.cache, key)
		c.pool.release(v.charge)
	}
}
func trapResidentBytes(f trap.Family) int64 {
	n := int64(512 + len(f.ID) + 8*(len(f.Signature)+len(f.Patterns)+len(f.URLs)))
	for _, v := range f.Destinations {
		n += int64(24 + len(v))
	}
	for key, v := range f.SitePatterns {
		n += int64(64 + len(key) + 8*len(v))
	}
	for _, v := range f.Observations {
		n += int64(128 + len(v.URI) + len(v.Site))
	}
	return n
}
func (c *residentTrapOwners) remember(key string, owner Owner, f trap.Family, digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if v, ok := c.cache[key]; ok {
		delete(c.cache, key)
		c.pool.release(v.charge)
	}
	charge := trapResidentBytes(f)
	if charge > c.pool.Capacity() {
		return
	}
	for !c.pool.tryTake(charge) {
		if len(c.cache) == 0 {
			return
		}
		c.evictOldestLocked()
	}
	c.tick++
	c.cache[key] = residentTrapCached{f, digest, owner, charge, c.tick}
}
func (p *evidencePreparation) finishTrapLeases(committed bool) {
	for key, lease := range p.trapLeases {
		if committed && lease.staged {
			lease.catalog.remember(key, lease.owner, lease.next, lease.header.Digest)
		}
		lease.unlock()
		delete(p.trapLeases, key)
	}
}
func (c *residentTrapOwners) prepare(t *evidenceTransaction, initial trap.Family, o trap.Observation, settings trap.Settings) (frontier.PreparedTrapUpdate, error) {
	p, ok := t.buffer.Engine.(*evidencePreparation)
	if !ok {
		return frontier.PreparedTrapUpdate{}, errors.New("resident family requires owned evidence preparation")
	}
	key := "trap/family/" + initial.ID
	if err := t.register(key); err != nil {
		return frontier.PreparedTrapUpdate{}, err
	}
	lease := p.trapLeases[key]
	if lease == nil {
		unlock, err := c.lab.lockOperationContext(t.ctx, "resident-trap/"+key)
		if err != nil {
			return frontier.PreparedTrapUpdate{}, err
		}
		keep := false
		defer func() {
			if !keep {
				unlock()
			}
		}()
		owner, err := p.manifest.RouteFamily(key)
		if err != nil {
			return frontier.PreparedTrapUpdate{}, err
		}
		h, err := (FamilyParts{t.buffer}).header(t.ctx, familyPrefix(key))
		var f trap.Family
		if errors.Is(err, ErrNotFound) {
			h = familyHeader{}
			f = initial
		} else if err != nil {
			return frontier.PreparedTrapUpdate{}, err
		} else {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				return frontier.PreparedTrapUpdate{}, ErrStaleOwner
			}
			cached, present := c.cache[key]
			if present {
				c.tick++
				cached.tick = c.tick
				c.cache[key] = cached
			}
			c.mu.Unlock()
			if present && cached.owner == owner && cached.digest == h.Digest {
				f = cached.family
			} else {
				f, _, err = (FamilyParts{t.buffer}).LoadTrap(t.ctx, key)
				if err != nil {
					return frontier.PreparedTrapUpdate{}, err
				}
			}
		}
		lease = &preparedTrapLease{catalog: c, key: key, owner: owner, next: f, header: h, unlock: unlock}
		if p.trapLeases == nil {
			p.trapLeases = map[string]*preparedTrapLease{}
		}
		p.trapLeases[key] = lease
		keep = true
	}
	prepared, next, err := prepareTrapLogAdvance(key, lease.header, lease.next, o, settings)
	if err != nil {
		return frontier.PreparedTrapUpdate{}, err
	}
	header := prepared.header
	changes := prepared.logWrites
	directory, _ := json.Marshal(key)
	changes = append(changes, Mutation{Record: Record{familyDirectoryKey(key), directory}})
	// All newly persisted references participate in the final protection fence.
	p.extraReferences = append(p.extraReferences, trapObservationReferences(o)...)
	if header.TrapLog.Checkpoint == header.TrapLog.Sequence {
		p.extraReferences = append(p.extraReferences, trapFamilyReferences(next)...)
	}
	for key := range prepared.Eligible {
		p.extraReferences = append(p.extraReferences, site.HTTPURL(key))
	}
	return frontier.PreparedTrapUpdate{FreshLinks: prepared.FreshLinks, Redundancy: prepared.Redundancy, Novelty: prepared.Novelty, Qualified: prepared.Qualified, Eligible: prepared.Eligible, Stage: func() error {
		if err := t.buffer.Commit(t.ctx, changes); err != nil {
			return fmt.Errorf("stage compact family: %w", err)
		}
		lease.next, lease.header, lease.staged = next, header, true
		return nil
	}}, nil
}
