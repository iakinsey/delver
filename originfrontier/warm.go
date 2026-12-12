package originfrontier

import "errors"

// WarmState is a data-only RAM-fixture projection. It contains no execution
// leases, delivery receipts, old indexes, page bodies or plaintext features.
// It is not yet the production checkpoint or shard-movement format.
type WarmState struct {
	Pending []Work
	Seen    map[string][]uint64
	History *HistoryState
}

// WarmSnapshot may only be called by the Core's exclusive owner.
func (c *Core) WarmSnapshot() WarmState {
	s := WarmState{Pending: c.Snapshot(), Seen: make(map[string][]uint64, len(c.seen))}
	if c.history != nil {
		s.History = c.history.snapshot()
	}
	for site, values := range c.seen {
		hashes := make([]uint64, 0, len(values))
		for hash := range values {
			hashes = append(hashes, hash)
		}
		s.Seen[site] = hashes
	}
	return s
}

func RestoreWarm(s WarmState) (*Core, error) {
	c := NewCore()
	for _, w := range s.Pending {
		if added, err := c.Add(w); err != nil {
			return nil, err
		} else if !added {
			return nil, errors.New("duplicate pending URL in RAM fixture")
		}
	}
	for site, hashes := range s.Seen {
		values := make(map[uint64]struct{}, len(hashes))
		for _, hash := range hashes {
			if _, present := values[hash]; !present {
				values[hash] = struct{}{}
				c.known++
			}
		}
		c.seen[site] = values
	}
	if s.History != nil {
		if len(s.Seen) > 0 {
			return nil, errors.New("ambiguous exact and approximate history")
		}
		h, err := restoreHistory(s.History)
		if err != nil {
			return nil, err
		}
		c.history = h
		c.seen = nil
		c.known = int(h.RetainedInsertions())
	}
	// Each comparison starts usefulness estimates afresh. This projection does
	// not claim to restore a running scheduler's learned state.
	return c, nil
}
