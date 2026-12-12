package frontiercodec

// Selection reads owner-held heaps and compact active descriptors. Binary-heap
// child cursors enumerate an origin's ordered work without cloning or sorting
// its backlog. Selected payloads are point-materialized outside the actor;
// cold/terminal history is never traversed to determine runnable order.
import (
	"container/heap"
	"context"
	"errors"

	"github.com/RaduBerinde/btreemap"
)

type residentRequestSelection struct {
	selected                                  []residentReadyRequest
	Origins, Inspected, Cooling, HostDeferred int
	More                                      bool
	PolicyDeferred                            int
}

// A bounded selection handle contains only resident ordering/identity state.
// The worker adapter merges handles across shards before loading any payload.
type residentReadyRequest struct {
	current residentRequestState
	depth   uint64
	retry   bool
	actor   *ResidentShard
	origin  string
}
type residentSelectionOrigin struct {
	origin   *residentOrigin
	capacity int
}
type residentSelectionNode struct {
	source int
	index  int
}
type residentSelectionHeap struct {
	nodes     []residentSelectionNode
	origins   []residentSelectionOrigin
	strategy  int
	afterSite string
}

func (h residentSelectionHeap) Len() int { return len(h.nodes) }
func (h residentSelectionHeap) Less(i, j int) bool {
	a, b := h.nodes[i], h.nodes[j]
	ao, bo := h.origins[a.source].origin, h.origins[b.source].origin
	if h.strategy == 2 && h.afterSite != "" && (ao.site > h.afterSite) != (bo.site > h.afterSite) {
		return ao.site > h.afterSite
	}
	ar, br := ao.queues[h.strategy].rows[a.index], bo.queues[h.strategy].rows[b.index]
	if c := compareResidentSlots(ar, br, h.strategy); c != 0 {
		return c < 0
	}
	return ar.id < br.id
}
func (h residentSelectionHeap) Swap(i, j int) { h.nodes[i], h.nodes[j] = h.nodes[j], h.nodes[i] }
func (h *residentSelectionHeap) Push(v interface{}) {
	h.nodes = append(h.nodes, v.(residentSelectionNode))
}
func (h *residentSelectionHeap) Pop() interface{} {
	n := len(h.nodes) - 1
	v := h.nodes[n]
	h.nodes = h.nodes[:n]
	return v
}

func (r *ResidentShard) selectRequests(ctx context.Context, q residentQuery) (residentRequestSelection, error) {
	if !r.requestOwner || q.limit < 1 || q.limit > 128 || q.strategy < 0 || q.strategy > 3 || q.class < 0 || q.class > 3 || q.originCapacity == nil {
		return residentRequestSelection{}, errorsLimit
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return residentRequestSelection{}, err
	}
	q.fullCandidates = true
	q.done = make(chan residentAnswer, 1)
	answer, err := r.answerResident(ctx, q)
	if err != nil {
		return residentRequestSelection{}, err
	}
	if answer.selection == nil {
		return residentRequestSelection{}, errors.New("request selection reply lacks state")
	}
	return *answer.selection, nil
}
func (s *residentState) selectRequests(q residentQuery) (out residentRequestSelection, err error) {
	var origins []residentSelectionOrigin
	var parked []*residentOrigin
	consider := func(o *residentOrigin) bool {
		out.Origins++
		if s.inFlightOrigins[o.origin] {
			parked = append(parked, o)
			return true
		}
		if s.originStatus[o.origin].Until() > q.now {
			out.Cooling++
			parked = append(parked, o)
			return true
		}
		capacity, e := q.originCapacity(o.origin)
		if e != nil {
			err = e
			return false
		}
		if capacity <= 0 {
			out.HostDeferred++
			parked = append(parked, o)
			return true
		}
		origins = append(origins, residentSelectionOrigin{o, min(capacity, q.limit)})
		return len(origins) < q.limit
	}
	if q.strategy == 2 {
		tree := s.siteHeads[q.class]
		total := tree.Len()
		visited := 0
		visit := func(_ string, o *residentOrigin) bool { visited++; return consider(o) && err == nil && visited < 128 }
		start := q.afterSite + "\x00\xff"
		if q.afterSite == "" {
			tree.AscendFunc(btreemap.Min[string](), btreemap.Max[string](), visit)
		} else {
			tree.AscendFunc(btreemap.GE(start), btreemap.Max[string](), visit)
			if err == nil && visited < 128 && len(origins) < q.limit {
				tree.AscendFunc(btreemap.Min[string](), btreemap.LT(start), visit)
			}
		}
		out.More = visited < total
	} else {
		h := &s.heads[q.class][q.strategy]
		total := h.Len()
		var ready []*residentOrigin
		for h.Len() > 0 && out.Origins < 128 && len(origins) < q.limit {
			o := heap.Pop(h).(*residentOrigin)
			before := len(origins)
			keepGoing := consider(o)
			if len(origins) > before || err != nil {
				ready = append(ready, o)
			}
			if !keepGoing || err != nil {
				break
			}
		}
		for _, o := range ready {
			heap.Push(h, o)
		}
		out.More = out.Origins < total
	}
	for _, o := range parked {
		o.parked[q.strategy] = true
		s.parked[q.class][q.strategy][o.origin] = o
		if o.position[q.strategy] >= 0 {
			heap.Remove(&s.heads[q.class][q.strategy], o.position[q.strategy])
		}
		if q.strategy == 2 {
			s.forgetSiteHead(o)
		}
	}
	if err != nil {
		return out, err
	}
	h := residentSelectionHeap{origins: origins, strategy: q.strategy, afterSite: q.afterSite}
	for i := range origins {
		heap.Push(&h, residentSelectionNode{source: i})
	}
	used := make([]int, len(origins))
	// At most128 request positions as well as128 origin probes in one actor pass.
	for h.Len() > 0 && out.Inspected < 128 && len(out.selected) < q.limit {
		n := heap.Pop(&h).(residentSelectionNode)
		source := origins[n.source]
		o := source.origin
		rows := o.queues[q.strategy].rows
		row := rows[n.index]
		out.Inspected++
		if used[n.source] >= source.capacity {
			continue
		}
		current, ok := s.requests[row.id]
		if !ok {
			return out, errors.New("resident ready head lacks its active request")
		}
		out.selected = append(out.selected, residentReadyRequest{current: current, depth: row.order.depth, retry: row.owner.class >= 2, origin: row.owner.origin})
		used[n.source]++
		if used[n.source] < source.capacity {
			for _, index := range []int{2*n.index + 1, 2*n.index + 2} {
				if index < len(rows) {
					heap.Push(&h, residentSelectionNode{source: n.source, index: index})
				}
			}
		}
	}
	out.More = out.More || h.Len() > 0
	return out, nil
}

func (r *ResidentShard) reservedReady(ctx context.Context, limit int) (residentRequestSelection, error) {
	if !r.requestOwner || limit < 1 || limit > 128 {
		return residentRequestSelection{}, errorsLimit
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return residentRequestSelection{}, err
	}
	answer, err := r.answerResident(ctx, residentQuery{recovery: 1, limit: limit, fullCandidates: true, done: make(chan residentAnswer, 1)})
	if err != nil {
		return residentRequestSelection{}, err
	}
	if answer.selection == nil {
		return residentRequestSelection{}, errors.New("recovery selection reply lacks state")
	}
	return *answer.selection, nil
}
