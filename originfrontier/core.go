package originfrontier

// Core has exactly one caller: its shard's command processor. It owns mutable
// scheduling state. It neither locks shared state nor queries a storage engine.
// Cold persistence, worker adaptation and protection are separate unfinished work;
// this kernel is not independently safe to use as a crawler resource.
import (
	"container/heap"
	"errors"
	"sort"
)

type Strategy string

const (
	BreadthFirst          Strategy = "breadth_first"
	DepthFirst            Strategy = "depth_first"
	HostDiverse           Strategy = "host_diverse"
	Adaptive              Strategy = "adaptive"
	TrapSurvey            Strategy = "trap_survey"
	trapSurveyExplore     Strategy = "trap_survey_explore"
	trapSurveyInvestigate Strategy = "trap_survey_investigate"
)

const priorityClassCount = 3

type Work struct {
	SurveyFamily                           string `json:",omitempty"`
	SurveyPriority                         int    `json:",omitempty"`
	Retry                                  bool   `json:",omitempty"`
	ID                                     uint64
	URL, Origin, Site, Source, Scope       string
	Depth, Hops                            int
	Repeated                               bool
	RepeatedExempt                         bool `json:",omitempty"`
	MessageID, RequestID, Extra, LastError string
	ReadyAt                                int64
	QueuedAt                               int64
	State                                  int
	QueueAttempts                          int
}

func betterPath(a, b Work) bool { return a.Hops < b.Hops || a.Hops == b.Hops && a.Depth < b.Depth }

// An administrative exemption changes scheduling class without manufacturing
// independent normal provenance. A discovery with normal provenance still wins
// over both repeated and temporarily exempt repeated work.
func mergeRepeatedClass(dst *Work, a, b Work) {
	dst.Repeated = a.Repeated && b.Repeated
	dst.RepeatedExempt = !dst.Repeated && (a.Repeated || a.RepeatedExempt) && (b.Repeated || b.RepeatedExempt)
}

func betterClass(a, b Work) bool {
	return !a.Repeated && b.Repeated || !a.Repeated && !a.RepeatedExempt && b.RepeatedExempt
}

type workItem struct {
	work      Work
	positions [2]int
}
type workHeap struct {
	max   bool
	items []*workItem
}

func (h workHeap) Len() int { return len(h.items) }
func (h workHeap) Less(i, j int) bool {
	a, b := h.items[i].work, h.items[j].work
	if a.Depth != b.Depth {
		if h.max {
			return a.Depth > b.Depth
		}
		return a.Depth < b.Depth
	}
	return a.ID < b.ID
}
func (h workHeap) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	k := 0
	if h.max {
		k = 1
	}
	h.items[i].positions[k] = i
	h.items[j].positions[k] = j
}
func (h *workHeap) Push(v interface{}) {
	e := v.(*workItem)
	k := 0
	if h.max {
		k = 1
	}
	e.positions[k] = len(h.items)
	h.items = append(h.items, e)
}
func (h *workHeap) Pop() interface{} {
	n := len(h.items) - 1
	v := h.items[n]
	h.items[n] = nil
	h.items = h.items[:n]
	k := 0
	if h.max {
		k = 1
	}
	v.positions[k] = -1
	return v
}

type origin struct {
	siteIndex  int
	name, site string
	queues     [2]workHeap
	positions  [3]int
}

func (o *origin) head(max bool) *workItem {
	k := 0
	if max {
		k = 1
	}
	if len(o.queues[k].items) == 0 {
		return nil
	}
	return o.queues[k].items[0]
}

type originHeap struct {
	kind    int
	origins []*origin
	scores  map[string]float64
}

func (h originHeap) Len() int { return len(h.origins) }
func (h originHeap) Less(i, j int) bool {
	a, b := h.origins[i], h.origins[j]
	if h.kind == 2 {
		sa, sb := h.scores[a.site], h.scores[b.site]
		if sa != sb {
			return sa > sb
		}
	}
	wa, wb := a.head(h.kind == 1).work, b.head(h.kind == 1).work
	if wa.Depth != wb.Depth {
		if h.kind == 1 {
			return wa.Depth > wb.Depth
		}
		return wa.Depth < wb.Depth
	}
	return wa.ID < wb.ID
}
func (h originHeap) Swap(i, j int) {
	h.origins[i], h.origins[j] = h.origins[j], h.origins[i]
	h.origins[i].positions[h.kind] = i
	h.origins[j].positions[h.kind] = j
}
func (h *originHeap) Push(v interface{}) {
	o := v.(*origin)
	o.positions[h.kind] = len(h.origins)
	h.origins = append(h.origins, o)
}
func (h *originHeap) Pop() interface{} {
	n := len(h.origins) - 1
	o := h.origins[n]
	h.origins[n] = nil
	h.origins = h.origins[:n]
	o.positions[h.kind] = -1
	return o
}

type Core struct {
	families          map[string]*Core
	familyOrder       []string
	familyPositions   map[string]int
	familyOrigins     map[string]map[string]int
	familyTurn        int
	survey            *[4]*Core
	surveyTurn        uint64
	surveyExploration int
	classes           *[priorityClassCount]*Core
	seen              map[string]map[uint64]struct{}
	history           *BoundedHistory
	known             int
	adaptiveTurn      uint64
	rewardSites       []string
	rewardTurn        int
	origins           map[string]*origin
	entries           map[uint64]*workItem
	urls              map[string]uint64
	ready             [3]originHeap
	sites             map[string][]*origin
	siteOrder         []string
	siteOffsets       map[string]int
	siteTurn          int
	originTurn        map[string]int
	scores            map[string]float64
	contentHashes     map[string][]string
	contentTurn       map[string]int
	originChecks      int
}

func NewCore() *Core {
	c := &Core{seen: map[string]map[uint64]struct{}{}, origins: map[string]*origin{}, entries: map[uint64]*workItem{}, urls: map[string]uint64{}, sites: map[string][]*origin{}, siteOffsets: map[string]int{}, originTurn: map[string]int{}, scores: map[string]float64{}, contentHashes: map[string][]string{}, contentTurn: map[string]int{}}
	for k := range c.ready {
		c.ready[k] = originHeap{kind: k, scores: c.scores}
	}
	return c
}
func (c *Core) refresh(o *origin) {
	for k := range c.ready {
		pos := o.positions[k]
		if o.head(false) == nil {
			if pos >= 0 {
				heap.Remove(&c.ready[k], pos)
			}
		} else if pos < 0 {
			heap.Push(&c.ready[k], o)
		} else {
			heap.Fix(&c.ready[k], pos)
		}
	}
}
func (c *Core) Add(w Work) (bool, error) {
	if c.classes != nil {
		return c.addClass(w)
	}
	if c.survey != nil {
		return c.addSurvey(w)
	}
	if c.families != nil {
		return c.addSurveyFamily(w)
	}
	if w.ID == 0 || w.URL == "" || w.Origin == "" || w.Site == "" || w.Depth < 0 || w.Hops < 0 {
		return false, errors.New("invalid work")
	}
	if id, ok := c.urls[w.URL]; ok {
		e := c.entries[id]
		if betterPath(w, e.work) {
			e.work.Depth, e.work.Hops, e.work.Source, e.work.Scope = w.Depth, w.Hops, w.Source, w.Scope
			o := c.origins[e.work.Origin]
			for k := range o.queues {
				if e.positions[k] >= 0 {
					heap.Fix(&o.queues[k], e.positions[k])
				}
			}
			c.refresh(o)
		}
		mergeRepeatedClass(&e.work, e.work, w)
		return false, nil
	}
	if _, ok := c.entries[w.ID]; ok {
		return false, errors.New("work ID already owns another URL")
	}
	o := c.origins[w.Origin]
	if o == nil {
		o = &origin{name: w.Origin, site: w.Site, positions: [3]int{-1, -1, -1}}
		o.queues[1].max = true
		c.origins[w.Origin] = o
		if _, ok := c.sites[w.Site]; !ok {
			c.siteOffsets[w.Site] = len(c.siteOrder)
			c.siteOrder = append(c.siteOrder, w.Site)
		}
		o.siteIndex = len(c.sites[w.Site])
		c.sites[w.Site] = append(c.sites[w.Site], o)
	} else if o.site != w.Site {
		return false, errors.New("origin changed canonical site")
	}
	w.Origin, w.Site = o.name, o.site
	e := &workItem{work: w, positions: [2]int{-1, -1}}
	c.entries[w.ID] = e
	c.urls[w.URL] = w.ID
	for k := range o.queues {
		heap.Push(&o.queues[k], e)
	}
	c.refresh(o)
	return true, nil
}
func (c *Core) Remove(id uint64) (Work, bool) { return c.remove(id, false) }
func (c *Core) remove(id uint64, temporary bool) (Work, bool) {
	if c.classes != nil {
		entry := c.entries[id]
		if entry == nil {
			return Work{}, false
		}
		work, ok := c.classes[workClass(entry.work)].remove(id, temporary)
		if ok {
			delete(c.entries, id)
			delete(c.urls, work.URL)
		}
		return work, ok
	}
	if c.survey != nil {
		e := c.entries[id]
		if e == nil {
			return Work{}, false
		}
		w, ok := c.survey[surveyClass(e.work)].remove(id, temporary)
		if ok {
			delete(c.entries, id)
			delete(c.urls, w.URL)
		}
		return w, ok
	}
	if c.families != nil {
		return c.removeSurveyFamily(id, temporary)
	}
	e := c.entries[id]
	if e == nil {
		return Work{}, false
	}
	o := c.origins[e.work.Origin]
	for k := range o.queues {
		if e.positions[k] >= 0 {
			heap.Remove(&o.queues[k], e.positions[k])
		}
	}
	c.refresh(o)
	delete(c.entries, id)
	delete(c.urls, e.work.URL)
	if !temporary && o.head(false) == nil {
		delete(c.origins, o.name)
		origins := c.sites[o.site]
		last := len(origins) - 1
		origins[o.siteIndex] = origins[last]
		origins[o.siteIndex].siteIndex = o.siteIndex
		origins[last] = nil
		origins = origins[:last]
		if len(origins) == 0 {
			delete(c.sites, o.site)
			delete(c.originTurn, o.site)
			i := c.siteOffsets[o.site]
			last := len(c.siteOrder) - 1
			c.siteOrder[i] = c.siteOrder[last]
			c.siteOffsets[c.siteOrder[i]] = i
			c.siteOrder[last] = ""
			c.siteOrder = c.siteOrder[:last]
			delete(c.siteOffsets, o.site)
		} else {
			c.sites[o.site] = origins
		}
	}
	return e.work, true
}
func (c *Core) Reward(site string, useful bool) {
	if site == "" {
		return
	}
	if _, exists := c.scores[site]; !exists {
		if len(c.rewardSites) == 4096 {
			old := c.rewardSites[c.rewardTurn]
			delete(c.scores, old)
			delete(c.contentHashes, old)
			delete(c.contentTurn, old)
			c.refreshRewardSite(old)
			c.rewardSites[c.rewardTurn] = site
			c.rewardTurn = (c.rewardTurn + 1) % 4096
		} else {
			c.rewardSites = append(c.rewardSites, site)
		}
	}
	v := 0.
	if useful {
		v = 1
	}
	c.scores[site] = .8*c.scores[site] + .2*v
	c.refreshRewardSite(site)
}

// ObserveContent uses only the existing body digest, with a 20-observation
// site window. It retains no content and shares the bounded site-score history.
func (c *Core) ObserveContent(site, digest string, html bool) {
	useful := html
	if html && digest != "" {
		for _, old := range c.contentHashes[site] {
			if old == digest {
				useful = false
				break
			}
		}
	}
	c.Reward(site, useful)
	if html && digest != "" {
		values := c.contentHashes[site]
		if len(values) < 20 {
			values = append(values, digest)
		} else {
			at := c.contentTurn[site] % 20
			values[at] = digest
			c.contentTurn[site]++
		}
		c.contentHashes[site] = values
	}
}
func (c *Core) Len() int { return len(c.entries) }

// Window temporarily advances resident heads, then restores all work. Busy
// origins are withheld once per pass, irrespective of their URL backlog. Broker
// admission remains authoritative when the worker later reserves/delivers work.
func (c *Core) Window(strategy Strategy, limit int, credits map[string]int, defaultCredit ...int) ([]Work, error) {
	return c.window(strategy, limit, credits, true, defaultCredit...)
}
func (c *Core) Peek(strategy Strategy, limit int, credits map[string]int, defaultCredit ...int) ([]Work, error) {
	return c.window(strategy, limit, credits, false, defaultCredit...)
}
func (c *Core) Advance(strategy Strategy, w Work) {
	if c.classes != nil {
		c.classes[workClass(w)].Advance(strategy, w)
		return
	}
	if c.survey != nil {
		c.survey[surveyClass(w)].Advance(HostDiverse, w)
		c.surveyTurn++
		return
	}
	if c.families != nil {
		c.advanceSurveyFamily(w)
		return
	}
	if strategy == HostDiverse || strategy == Adaptive && c.adaptiveTurn%5 == 4 {
		if i, ok := c.siteOffsets[w.Site]; ok {
			c.siteTurn = i + 1
		}
		if o := c.origins[w.Origin]; o != nil {
			c.originTurn[w.Site] = o.siteIndex + 1
		}
	}
	if strategy == Adaptive {
		c.adaptiveTurn++
	}
}
func (c *Core) window(strategy Strategy, limit int, credits map[string]int, commitTurns bool, defaultCredit ...int) ([]Work, error) {
	if c.classes != nil {
		return nil, errors.New("priority indexed core requires explicit class selection")
	}
	if c.survey != nil {
		return c.surveyWindow(strategy, limit, credits, commitTurns, defaultCredit...)
	}
	if c.families != nil {
		return c.surveyFamilyWindow(limit, credits, defaultCredit...)
	}
	if limit < 1 || limit > 128 {
		return nil, errors.New("window must be 1–128")
	}
	if strategy != BreadthFirst && strategy != DepthFirst && strategy != HostDiverse && strategy != Adaptive {
		return nil, errors.New("unsupported strategy")
	}
	kind := 0
	if strategy == DepthFirst {
		kind = 1
	}
	if strategy == Adaptive {
		kind = 2
	}
	c.originChecks = 0
	siteTurn, adaptiveTurn := c.siteTurn, c.adaptiveTurn
	originTurns := map[string]int{}
	quota := map[string]int{}
	var held []*origin
	var taken []Work
	defer func() {
		if commitTurns {
			c.siteTurn = siteTurn
			c.adaptiveTurn = adaptiveTurn
			for site, turn := range originTurns {
				c.originTurn[site] = turn
			}
		}
		for _, w := range taken {
			_, _ = c.Add(w)
		}
		for _, o := range held {
			c.refresh(o)
		}
	}()
	hold := func(o *origin) {
		for k := range c.ready {
			if o.positions[k] >= 0 {
				heap.Remove(&c.ready[k], o.positions[k])
			}
		}
		held = append(held, o)
	}
	diverse := func() *origin {
		for n := 0; n < len(c.siteOrder); n++ {
			site := c.siteOrder[siteTurn%len(c.siteOrder)]
			siteTurn++
			origins := c.sites[site]
			if _, ok := originTurns[site]; !ok {
				originTurns[site] = c.originTurn[site]
			}
			for j := 0; j < len(origins); j++ {
				pos := originTurns[site] % len(origins)
				originTurns[site]++
				o := origins[pos]
				if o.positions[0] >= 0 {
					return o
				}
			}
		}
		return nil
	}
	for len(taken) < limit {
		var o *origin
		if strategy == HostDiverse || strategy == Adaptive && adaptiveTurn%5 == 4 {
			o = diverse()
		} else if c.ready[kind].Len() > 0 {
			o = c.ready[kind].origins[0]
		}
		if o == nil {
			break
		}
		n, ok := quota[o.name]
		if !ok {
			c.originChecks++
			n = limit
			if credits != nil {
				var exists bool
				n, exists = credits[o.name]
				if !exists && len(defaultCredit) > 0 {
					n = defaultCredit[0]
				}
			}
			quota[o.name] = n
		}
		if n < 1 {
			hold(o)
			continue
		}
		e := o.head(strategy == DepthFirst)
		w, _ := c.remove(e.work.ID, true)
		taken = append(taken, w)
		if strategy == Adaptive {
			adaptiveTurn++
		}
		quota[o.name]--
	}
	return taken, nil
}

// Administrative snapshot only. Ordinary scheduling never calls this method.
func (c *Core) Snapshot() []Work {
	rows := make([]Work, 0, len(c.entries))
	for _, e := range c.entries {
		rows = append(rows, e.work)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}
