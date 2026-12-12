package frontiercodec

import "sync/atomic"

// ResidentMemory is shared across physical owners. A skewed site can use spare
// working memory without multiplying the configured budget by shard count.
// This accounts retained scheduling structures, not total process memory.
type ResidentMemory struct {
	limit      int64
	reclaim    func(int64)
	used, peak atomic.Int64
}

func NewResidentMemory(limit int64) *ResidentMemory { return &ResidentMemory{limit: limit} }
func (m *ResidentMemory) take(n int64) bool {
	if m.tryTake(n) {
		return true
	}
	if m.reclaim != nil {
		m.reclaim(n)
		return m.tryTake(n)
	}
	return false
}
func (m *ResidentMemory) tryTake(n int64) bool {
	for {
		old := m.used.Load()
		if n < 0 || old > m.limit-n {
			return false
		}
		if m.used.CompareAndSwap(old, old+n) {
			for {
				peak := m.peak.Load()
				if peak >= old+n || m.peak.CompareAndSwap(peak, old+n) {
					break
				}
			}
			return true
		}
	}
}
func (m *ResidentMemory) release(n int64) { m.used.Add(-n) }
func (m *ResidentMemory) Used() int64     { return m.used.Load() }
func (m *ResidentMemory) Peak() int64     { return m.peak.Load() }
func (m *ResidentMemory) Capacity() int64 { return m.limit }
