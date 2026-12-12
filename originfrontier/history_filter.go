package originfrontier

// BoundedHistory is a four-way set-associative fingerprint/path cache. It is a
// scheduling hint, never protection or proof of a fetch. Eviction permits a
// repeat lookup/revisit; it cannot make an unrelated fingerprint match. Better
// pending paths and normal provenance bypass suppression. Each owner is the
// sole caller; the cache contains no URLs, pointers or application locks.
import (
	"errors"
	"math"
	"sort"
)

const historyWays = 4
const historySlotBytes = 32
const historyOccupied = 1
const historyCompleted = 2
const historyRepeated = 4
const historyRepeatedExempt = 8

type historySlot struct {
	Fingerprint, Clock uint64
	Depth, Hops        uint32
	Flags              uint64
}
type BoundedHistory struct {
	slots                               []historySlot
	count, clock, generation, evictions uint64
}

func NewBoundedHistory(bytes int) (*BoundedHistory, error) {
	if bytes < 1024 || bytes > 64<<20 || bytes&(bytes-1) != 0 {
		return nil, errors.New("history budget must be a power of two between 1 KiB and 64 MiB")
	}
	return &BoundedHistory{slots: make([]historySlot, bytes/historySlotBytes)}, nil
}
func historyMix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}
func (h *BoundedHistory) bucket(hash uint64) []historySlot {
	start := int(historyMix(hash)&uint64(len(h.slots)/historyWays-1)) * historyWays
	return h.slots[start : start+historyWays]
}
func (h *BoundedHistory) find(hash uint64) *historySlot {
	group := h.bucket(hash)
	for i := range group {
		if group[i].Flags&historyOccupied != 0 && group[i].Fingerprint == hash {
			return &group[i]
		}
	}
	return nil
}
func (h *BoundedHistory) Contains(hash uint64) bool { return h.find(hash) != nil }
func (h *BoundedHistory) Suppresses(w Work) bool {
	entry := h.find(URLFingerprint(w.URL))
	if entry == nil {
		return false
	}
	if entry.Flags&historyCompleted != 0 {
		h.touch(entry)
		return true
	}
	if !w.Repeated && entry.Flags&historyRepeated != 0 {
		return false
	}
	if !w.Repeated && !w.RepeatedExempt && entry.Flags&historyRepeatedExempt != 0 {
		return false
	}
	better := int64(w.Hops) < int64(entry.Hops) || int64(w.Hops) == int64(entry.Hops) && int64(w.Depth) < int64(entry.Depth)
	if !better {
		h.touch(entry)
	}
	return !better
}
func (h *BoundedHistory) touch(entry *historySlot) {
	if h.clock == math.MaxUint64 {
		return
	} // Saturation only affects eviction preference.
	h.clock++
	entry.Clock = h.clock
}
func (h *BoundedHistory) slot(hash uint64) *historySlot {
	if entry := h.find(hash); entry != nil {
		return entry
	}
	group := h.bucket(hash)
	victim := 0
	for i := range group {
		if group[i].Flags&historyOccupied == 0 {
			h.count++
			group[i] = historySlot{Fingerprint: hash, Flags: historyOccupied}
			return &group[i]
		}
		if group[i].Clock < group[victim].Clock {
			victim = i
		}
	}
	h.evictions++
	group[victim] = historySlot{Fingerprint: hash, Flags: historyOccupied}
	return &group[victim]
}
func (h *BoundedHistory) Insert(hash uint64) {
	entry := h.slot(hash)
	entry.Flags = historyOccupied | historyCompleted
	h.touch(entry)
}
func (h *BoundedHistory) Pending(w Work) {
	hash := URLFingerprint(w.URL)
	if w.Depth < 0 || w.Hops < 0 || uint64(w.Depth) > math.MaxUint32 || uint64(w.Hops) > math.MaxUint32 {
		if entry := h.find(hash); entry != nil {
			*entry = historySlot{}
			h.count--
		}
		return
	}
	entry := h.slot(hash)
	entry.Depth, entry.Hops = uint32(w.Depth), uint32(w.Hops)
	entry.Flags = historyOccupied
	if w.Repeated {
		entry.Flags |= historyRepeated
	}
	if w.RepeatedExempt {
		entry.Flags |= historyRepeatedExempt
	}
	h.touch(entry)
}
func (h *BoundedHistory) Clear()                     { clear(h.slots); h.count, h.clock = 0, 0; h.generation++ }
func (h *BoundedHistory) Bytes() int                 { return len(h.slots) * historySlotBytes }
func (h *BoundedHistory) RetainedInsertions() uint64 { return h.count }
func (c *Core) BoundHistory(bytes int) error {
	if c.history != nil {
		if c.history.Bytes() != bytes {
			return errors.New("cannot resize populated history without rebuilding from fingerprints")
		}
		return nil
	}
	h, err := NewBoundedHistory(bytes)
	if err != nil {
		return err
	}
	// A bounded cache evicts by insertion order. Restore a reproducible order
	// rather than letting randomized map iteration choose surviving hints.
	sites := make([]string, 0, len(c.seen))
	for site := range c.seen {
		sites = append(sites, site)
	}
	sort.Strings(sites)
	for _, site := range sites {
		hashes := make([]uint64, 0, len(c.seen[site]))
		for hash := range c.seen[site] {
			hashes = append(hashes, hash)
		}
		sort.Slice(hashes, func(i, j int) bool { return hashes[i] < hashes[j] })
		for _, hash := range hashes {
			h.Insert(hash)
		}
	}
	// Pending hints are newest and preserve their existing durable ID order.
	for _, work := range c.Snapshot() {
		h.Pending(work)
	}
	c.history = h
	c.seen = nil
	c.known = int(h.RetainedInsertions())
	return nil
}

// Only private warm fixtures use this representation. Bloom snapshots cannot
// be converted back into fingerprints; rebuild those hints from permitted URLs.
type HistoryState struct {
	Version                             int
	Slots                               []historySlot
	Count, Clock, Generation, Evictions uint64
	Current, Previous                   []uint64 `json:",omitempty"`
	PreviousCount                       uint64   `json:",omitempty"`
}

func (h *BoundedHistory) snapshot() *HistoryState {
	return &HistoryState{Version: 3, Slots: append([]historySlot(nil), h.slots...), Count: h.count, Clock: h.clock, Generation: h.generation, Evictions: h.evictions}
}
func restoreHistory(state *HistoryState) (*BoundedHistory, error) {
	if state.Version != 2 && state.Version != 3 || len(state.Current) != 0 || len(state.Previous) != 0 {
		return nil, errors.New("legacy Bloom hints require rebuilding from permitted URL metadata")
	}
	h, err := NewBoundedHistory(len(state.Slots) * historySlotBytes)
	if err != nil {
		return nil, err
	}
	var occupied uint64
	for i, entry := range state.Slots {
		allowed := uint64(historyOccupied | historyCompleted | historyRepeated)
		if state.Version == 3 {
			allowed |= historyRepeatedExempt
		}
		if entry.Flags & ^allowed != 0 || entry.Flags&historyRepeated != 0 && entry.Flags&historyRepeatedExempt != 0 || entry.Clock > state.Clock {
			return nil, errors.New("invalid fingerprint cache entry")
		}
		if entry.Flags&historyOccupied != 0 {
			if int(historyMix(entry.Fingerprint)&uint64(len(h.slots)/historyWays-1)) != i/historyWays {
				return nil, errors.New("fingerprint in wrong cache bucket")
			}
			occupied++
		}
	}
	if occupied != state.Count {
		return nil, errors.New("invalid fingerprint cache occupancy")
	}
	copy(h.slots, state.Slots)
	h.count, h.clock, h.generation, h.evictions = state.Count, state.Clock, state.Generation, state.Evictions
	return h, nil
}

func (h *BoundedHistory) pendingFingerprint(uri string) bool {
	entry := h.find(URLFingerprint(uri))
	return entry != nil && entry.Flags&historyCompleted == 0
}
