package originfrontier

import (
	"container/heap"
	"errors"
)

// Both resident indexes belong to the SAME shard command owner. Entries are
// disjoint between classes, and the parent's lookup maps refer to those exact
// entries: no second payload, history filter, worker, lock or queue is created.
func (c *Core) enableClasses() error {
	if c.classes != nil {
		return nil
	}
	rows := c.Snapshot()
	c.classes = &[priorityClassCount]*Core{NewCore(), NewCore(), NewCore()}
	for _, part := range c.classes {
		for site, score := range c.scores {
			part.scores[site] = score
		}
	}
	c.entries = make(map[uint64]*workItem, len(rows))
	c.urls = make(map[string]uint64, len(rows))
	c.origins = map[string]*origin{}
	c.sites = map[string][]*origin{}
	c.siteOrder = nil
	c.siteOffsets = map[string]int{}
	c.originTurn = map[string]int{}
	for k := range c.ready {
		c.ready[k] = originHeap{kind: k, scores: c.scores}
	}
	for _, w := range rows {
		if _, err := c.addClass(w); err != nil {
			return err
		}
	}
	return nil
}
func workClass(w Work) int {
	if w.Retry {
		return 2
	}
	if w.Repeated {
		return 1
	}
	return 0
}
func (c *Core) addClass(w Work) (bool, error) {
	if w.ID == 0 || w.URL == "" || w.Origin == "" || w.Site == "" || w.Depth < 0 || w.Hops < 0 {
		return false, errors.New("invalid work")
	}
	if oldID, ok := c.urls[w.URL]; ok {
		old := c.entries[oldID].work
		merged := old
		if betterPath(w, old) {
			merged.Depth, merged.Hops, merged.Source, merged.Scope = w.Depth, w.Hops, w.Source, w.Scope
		}
		mergeRepeatedClass(&merged, old, w)
		if workClass(merged) != workClass(old) {
			c.classes[workClass(old)].Remove(oldID)
			if _, err := c.classes[workClass(merged)].Add(merged); err != nil {
				return false, err
			}
		} else {
			if _, err := c.classes[workClass(old)].Add(w); err != nil {
				return false, err
			}
		}
		c.entries[oldID] = c.classes[workClass(merged)].entries[oldID]
		return false, nil
	}
	if _, ok := c.entries[w.ID]; ok {
		return false, errors.New("work ID already owns another URL")
	}
	part := c.classes[workClass(w)]
	added, err := part.Add(w)
	if err != nil {
		return false, err
	}
	c.entries[w.ID] = part.entries[w.ID]
	c.urls[w.URL] = w.ID
	return added, nil
}
func (c *Core) PeekClass(strategy Strategy, limit int, credits map[string]int, class int, defaultCredit ...int) ([]Work, error) {
	if c.classes == nil || class < 0 || class >= priorityClassCount {
		return nil, errors.New("resident priority class required")
	}
	rows, err := c.classes[class].Peek(strategy, limit, credits, defaultCredit...)
	for _, w := range rows {
		c.entries[w.ID] = c.classes[class].entries[w.ID]
	}
	c.originChecks = c.classes[class].originChecks
	return rows, err
}
func (c *Core) originPending(name string) int {
	if c.families != nil {
		n := 0
		for family := range c.familyOrigins[name] {
			n += c.families[family].originPending(name)
		}
		return n
	}
	if c.survey != nil {
		n := 0
		for _, part := range c.survey {
			n += part.originPending(name)
		}
		return n
	}
	if c.classes != nil {
		var n int
		for _, part := range c.classes {
			n += part.originPending(name)
		}
		return n
	}
	if o := c.origins[name]; o != nil {
		return o.queues[0].Len()
	}
	return 0
}
func (c *Core) originIDs(name string) []uint64 {
	if c.families != nil {
		return c.surveyFamilyOriginIDs(name)
	}
	if c.survey != nil {
		return c.surveyOriginIDs(name)
	}
	if c.classes != nil {
		var ids []uint64
		for _, part := range c.classes {
			ids = append(ids, part.originIDs(name)...)
		}
		return ids
	}
	var ids []uint64
	if o := c.origins[name]; o != nil {
		ids = make([]uint64, 0, o.queues[0].Len())
		for _, e := range o.queues[0].items {
			ids = append(ids, e.work.ID)
		}
	}
	return ids
}
func (c *Core) refreshRewardSite(site string) {
	if c.classes != nil {
		for _, part := range c.classes {
			if score, ok := c.scores[site]; ok {
				part.scores[site] = score
			} else {
				delete(part.scores, site)
			}
			part.refreshRewardSite(site)
		}
		return
	}
	for _, o := range c.sites[site] {
		if o.positions[2] >= 0 {
			heap.Fix(&c.ready[2], o.positions[2])
		}
	}
}
func (c *Core) clearClassRewards() {
	if c.classes == nil {
		heap.Init(&c.ready[2])
		return
	}
	for _, part := range c.classes {
		clear(part.scores)
		heap.Init(&part.ready[2])
	}
}
