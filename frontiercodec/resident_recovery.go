package frontiercodec

// Recovery streams contain active reservations/retry deadlines only. They are
// rebuilt from the typed journal and never walk terminal/seen URL history.
import (
	"container/heap"
	"context"
	"errors"
)

type residentRecovery struct {
	id             int64
	origin, site   string
	stamp          int64
	depth          uint64
	retry          bool
	kind, position int
}
type residentRecoveryHeap []*residentRecovery

func (h residentRecoveryHeap) Len() int { return len(h) }
func (h residentRecoveryHeap) Less(i, j int) bool {
	if h[i].stamp != h[j].stamp {
		return h[i].stamp < h[j].stamp
	}
	return h[i].id < h[j].id
}
func (h residentRecoveryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].position = i
	h[j].position = j
}
func (h *residentRecoveryHeap) Push(v interface{}) {
	r := v.(*residentRecovery)
	r.position = len(*h)
	*h = append(*h, r)
}
func (h *residentRecoveryHeap) Pop() interface{} {
	n := len(*h) - 1
	r := (*h)[n]
	(*h)[n] = nil
	*h = (*h)[:n]
	r.position = -1
	return r
}
func recoveryBytes(r *residentRecovery) int64 { return int64(128 + len(r.origin) + len(r.site)) }
func (s *residentState) removeRecovery(id int64) {
	r := s.recovery[id]
	if r == nil {
		return
	}
	heap.Remove(&s.recoveryHeads[r.kind], r.position)
	delete(s.recovery, id)
	charge := recoveryBytes(r)
	s.bytes -= charge
	s.releaseMemory(charge)
}
func (s *residentState) insertRecovery(r *residentRecovery) error {
	charge := recoveryBytes(r)
	if !s.takeMemory(charge) {
		return errors.New("resident recovery working budget exhausted")
	}
	s.recovery[r.id] = r
	heap.Push(&s.recoveryHeads[r.kind], r)
	s.bytes += charge
	return nil
}
func (s *residentState) recoveryHints(kind, limit int, until int64) []Head {
	var saved []*residentRecovery
	var out []Head
	h := &s.recoveryHeads[kind]
	for h.Len() > 0 && len(out) < limit {
		r := (*h)[0]
		if kind == 1 && r.stamp > until {
			break
		}
		heap.Pop(h)
		saved = append(saved, r)
		out = append(out, Head{ID: r.id, Origin: r.origin, Site: r.site, Order: number(uint64(r.stamp))})
	}
	for _, r := range saved {
		heap.Push(h, r)
	}
	return out
}
func (r *ResidentShard) Recovery(ctx context.Context, kind string, until int64, limit int) ([]Head, error) {
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return nil, err
	}
	stream := 0
	switch kind {
	case "reserved":
		stream = 1
	case "retry":
		stream = 2
	default:
		return nil, errors.New("unknown resident recovery stream")
	}
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	return r.queryResident(ctx, residentQuery{recovery: stream, until: until, limit: limit, done: make(chan residentAnswer, 1)})
}
