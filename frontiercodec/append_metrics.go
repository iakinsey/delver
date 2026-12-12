package frontiercodec

import "time"

// Fixed histograms avoid retaining per-write timing samples. Percentiles are
// labelled upper bounds:1ms bins through100ms, then exponentially wider bins.
type appendTiming struct {
	bins       [128]uint64
	count      uint64
	total, max time.Duration
}

func (t *appendTiming) add(elapsed time.Duration) {
	slot := int(elapsed / time.Millisecond)
	if slot > 100 {
		slot = 101
		bound := 200 * time.Millisecond
		for elapsed > bound && slot < 127 {
			bound *= 2
			slot++
		}
	}
	if slot < 0 {
		slot = 0
	}
	t.bins[slot]++
	t.count++
	t.total += elapsed
	if elapsed > t.max {
		t.max = elapsed
	}
}
func (t *appendTiming) upper(percent uint64) int64 {
	target := (t.count*percent + 99) / 100
	if target == 0 {
		return 0
	}
	var seen uint64
	for i, n := range t.bins {
		seen += n
		if seen >= target {
			if i <= 100 {
				return int64(i + 1)
			}
			return int64(200) << uint(i-101)
		}
	}
	return int64(t.max/time.Millisecond) + 1
}
func (s *AppendProjection) Metrics() map[string]int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := map[string]int64{"debt_bytes": s.debt, "peak_debt_bytes": s.peakDebt, "debt_frames": int64(s.sequence - s.projected), "peak_debt_frames": s.peakFrames, "peak_debt_age_ms": s.peakAge.Milliseconds(), "journal_bytes": s.journalBytes, "projection_passes": int64(s.projectionTime.count), "projection_pass_p99_upper_ms": s.projectionTime.upper(99), "projection_pass_max_us": s.projectionTime.max.Microseconds(), "append_sync_count": int64(s.appendTime.count), "append_sync_p99_upper_ms": s.appendTime.upper(99), "append_sync_max_us": s.appendTime.max.Microseconds()}
	return result
}
