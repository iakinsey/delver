package frontiercodec

import "context"

// Counts reports only authoritative current admission and durable source debt.
// Historical totals are intentionally absent until their captured ledgers are
// migrated; an absent historical measurement must not masquerade as zero.
func (s *ResidentFrontier) Counts() (map[string]int64, error) {
	if err := s.healthError(); err != nil {
		return nil, err
	}
	s.capacity.Lock()
	active := s.active
	s.capacity.Unlock()
	out := map[string]int64{"pending_and_active": active, "deferred_discoveries": 0, "staged_chunks": 0}
	for _, engine := range s.engines {
		counts, err := readStageCounts(context.Background(), engine)
		if err != nil {
			return nil, err
		}
		out["deferred_discoveries"] += counts.Events
		out["staged_chunks"] += counts.Chunks
	}
	return out, nil
}
