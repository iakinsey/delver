package frontiercodec

import (
	"container/heap"
	"strings"

	"github.com/RaduBerinde/btreemap"
)

// The active site directory supports logarithmic host-diverse continuation.
// It contains origin heads only, never retained URLs or terminal history.
func (s *residentState) rememberSiteHead(o *residentOrigin) {
	if o.queues[2].Len() == 0 || o.parked[2] {
		s.forgetSiteHead(o)
		return
	}
	key := string(o.queues[2].rows[0].orderKey(2)) + "\x00" + o.origin
	if key == o.siteHeadKey {
		return
	}
	s.forgetSiteHead(o)
	s.siteHeads[o.class].ReplaceOrInsert(key, o)
	o.siteHeadKey = key
}
func (s *residentState) forgetSiteHead(o *residentOrigin) {
	if o.siteHeadKey != "" {
		s.siteHeads[o.class].Delete(o.siteHeadKey)
		o.siteHeadKey = ""
	}
}
func (s *residentState) selectSiteHeads(q residentQuery) []Head {
	tree := s.siteHeads[q.class]
	start := q.afterSite + "\x00\xff"
	var out []Head
	var parked []*residentOrigin
	visited := 0
	visit := func(_ string, o *residentOrigin) bool {
		visited++
		if s.inFlightOrigins[o.origin] || s.originStatus[o.origin].Until() > q.now || !q.admit(o.origin) {
			parked = append(parked, o)
		} else {
			row := o.queues[2].rows[0]
			out = append(out, Head{ID: row.id, Origin: o.origin, Site: o.site, Order: row.orderKey(2)})
		}
		return visited < 128 && len(out) < q.limit
	}
	if q.afterSite == "" {
		tree.AscendFunc(btreemap.Min[string](), btreemap.Max[string](), visit)
	} else {
		tree.AscendFunc(btreemap.GE(start), btreemap.Max[string](), visit)
		if visited < 128 && len(out) < q.limit {
			tree.AscendFunc(btreemap.Min[string](), btreemap.LT(start), visit)
		}
	}
	// Mutation occurs after iteration; no clone or full-origin copy is necessary.
	for _, o := range parked {
		o.parked[2] = true
		s.parked[o.class][2][o.origin] = o
		if o.position[2] >= 0 {
			heap.Remove(&s.heads[o.class][2], o.position[2])
		}
		s.forgetSiteHead(o)
	}
	return out
}
func newResidentSiteHeads() [4]*btreemap.BTreeMap[string, *residentOrigin] {
	var trees [4]*btreemap.BTreeMap[string, *residentOrigin]
	for i := range trees {
		trees[i] = btreemap.New[string, *residentOrigin](16, strings.Compare)
	}
	return trees
}
