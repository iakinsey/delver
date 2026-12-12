package flow

import "sync"

// OriginAccount accounts for durable outstanding requests, not HTTP permits.
// The HTTP gates remain authoritative for delays, redirects and connections.
// All state is reconstructed from existing request records at queue startup.
type OriginAccount struct {
	broker   *broker
	key      string
	limit    int
	hard     int
	owners   map[string]*originOwner
	counts   map[string]*originCounts
	local    map[string]*originCounts // aggregate across this controller's queues
	closed   bool
	paused   bool
	deferred int64
}
type originCounts struct{ owned, leased int }
type originOwner struct {
	origin            string
	committed, leased bool
	publicationRefs   int
	leaseGeneration   uint64
}

func (c *Controller) OriginAccount(queueKey string, localLimit int) *OriginAccount {
	b := c.broker
	b.originMu.Lock()
	defer b.originMu.Unlock()
	if b.originAccounts == nil {
		b.originAccounts = map[string]*OriginAccount{}
		b.originCounts = map[string]*originCounts{}
		b.originChanged = make(chan struct{})
	}
	key := c.key + "\x00" + queueKey
	if a := b.originAccounts[key]; a != nil {
		return a
	}
	if localLimit < 1 {
		localLimit = 1
	}
	if c.originLocal == nil {
		c.originLocal = map[string]*originCounts{}
	}
	a := &OriginAccount{broker: b, key: key, limit: localLimit, local: c.originLocal, owners: map[string]*originOwner{}, counts: map[string]*originCounts{}}
	b.originAccounts[key] = a
	return a
}
func (a *OriginAccount) ceiling() int { return a.broker.Limits().HostConcurrency }

// Changes wakes native publishers when durable ownership or delivery capacity
// is released. The existing polling interval remains the recovery fallback.
func (a *OriginAccount) Changes() <-chan struct{} {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed {
		return nil
	}
	return a.broker.originChanged
}
func (a *OriginAccount) changed() {
	close(a.broker.originChanged)
	a.broker.originChanged = make(chan struct{})
}
func originCount(m map[string]*originCounts, k string) *originCounts {
	if m[k] == nil {
		m[k] = &originCounts{}
	}
	return m[k]
}
func (a *OriginAccount) available(id, origin string, n int) bool {
	if a.closed || a.paused {
		return false
	}
	if old := a.owners[id]; old != nil {
		return old.origin == origin
	}
	if a.hard > 0 && len(a.owners) >= a.hard {
		return false
	}
	local, shared := a.local[origin], a.broker.originCounts[origin]
	return (local == nil || local.owned < a.limit) && (shared == nil || shared.owned < n)
}
func (a *OriginAccount) SetHardLimit(n int) {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	a.hard = n
}
func (a *OriginAccount) PublicationReady(id, origin string) bool {
	n := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	return a.available(id, origin, n)
}

// PublicationCapacity is an advisory count for previously unowned work. Exact
// message replay still uses PublicationReady, which recognizes existing owners.
// Acquisition and the HTTP gates remain authoritative after this snapshot.
func (a *OriginAccount) PublicationCapacity(origin string) int {
	ceiling := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed || a.paused {
		return 0
	}
	capacity := min(a.limit, ceiling)
	if local := a.local[origin]; local != nil {
		capacity = min(capacity, a.limit-local.owned)
	}
	if shared := a.broker.originCounts[origin]; shared != nil {
		capacity = min(capacity, ceiling-shared.owned)
	}
	if a.hard > 0 {
		capacity = min(capacity, a.hard-len(a.owners))
	}
	return max(0, capacity)
}
func (a *OriginAccount) TakePublication(id, origin string) (func(), bool) {
	n := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if !a.available(id, origin, n) {
		a.deferred++
		return nil, false
	}
	owner := a.owners[id]
	if owner == nil {
		owner = a.add(id, origin)
	}
	owner.publicationRefs++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.broker.originMu.Lock()
			defer a.broker.originMu.Unlock()
			if a.owners[id] != owner {
				return
			}
			owner.publicationRefs--
			if owner.publicationRefs == 0 && !owner.committed {
				a.remove(id)
			}
		})
	}, true
}
func (a *OriginAccount) add(id, origin string) *originOwner {
	x := &originOwner{origin: origin}
	a.owners[id] = x
	originCount(a.counts, origin).owned++
	if !a.paused {
		originCount(a.local, origin).owned++
		originCount(a.broker.originCounts, origin).owned++
	}
	return x
}
func (a *OriginAccount) unlease(x *originOwner) {
	if x.leased {
		x.leased = false
		a.counts[x.origin].leased--
		a.local[x.origin].leased--
		a.broker.originCounts[x.origin].leased--
		if a.paused {
			a.local[x.origin].owned--
			a.broker.originCounts[x.origin].owned--
			pruneOriginCounts(a.local, x.origin)
			pruneOriginCounts(a.broker.originCounts, x.origin)
		}
		a.changed()
	}
}
func (a *OriginAccount) remove(id string) {
	x := a.owners[id]
	if x == nil {
		return
	}
	committed := x.committed
	a.unlease(x)
	a.counts[x.origin].owned--
	if !a.paused {
		a.local[x.origin].owned--
		a.broker.originCounts[x.origin].owned--
	}
	delete(a.owners, id)
	if a.counts[x.origin].owned == 0 {
		delete(a.counts, x.origin)
	}
	pruneOriginCounts(a.local, x.origin)
	pruneOriginCounts(a.broker.originCounts, x.origin)
	// Failed speculative publication must not wake its own publisher in a
	// retry loop. Only durable ownership release needs a prompt refill;
	// failed reservation/queue transactions retain the existing polling retry.
	if committed {
		a.changed()
	}
}

// Observe is called only after a confirmed commit (or during startup recovery).
func (a *OriginAccount) Observe(id, origin, state string) {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed {
		return
	}
	if state != "pending" && state != "leased" {
		a.remove(id)
		return
	}
	x := a.owners[id]
	if x != nil && x.origin != origin {
		a.remove(id)
		x = nil
	}
	if x == nil {
		x = a.add(id, origin)
	}
	x.committed = true
	// A pending commit may race a pre-lease admission handshake. Only
	// the delivery release (or terminal removal) may release its host credit.
}

// TryLease never waits for a host while owning a process execution permit.
// Legacy excess pending work may exist, but at most the existing host ceiling
// may enter execution. A release is safe after purge, replay and shutdown.
func (a *OriginAccount) TryLease(id, origin string) (func(), bool) {
	n := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed || a.paused {
		return nil, false
	}
	x := a.owners[id]
	if x == nil || x.origin != origin || x.leased {
		return nil, false
	}
	if a.local[origin].leased >= a.limit || a.broker.originCounts[origin].leased >= n {
		a.deferred++
		return nil, false
	}
	x.leased = true
	x.leaseGeneration++
	generation := x.leaseGeneration
	a.counts[origin].leased++
	a.local[origin].leased++
	a.broker.originCounts[origin].leased++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.broker.originMu.Lock()
			defer a.broker.originMu.Unlock()
			if x.leaseGeneration == generation {
				a.unlease(x)
			}
		})
	}, true
}

// IsLeased reports the ownership already maintained by the native queue's
// admission account. It does not acquire another lease or change capacity.
func (a *OriginAccount) IsLeased(id string) bool {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	x := a.owners[id]
	return x != nil && x.leased
}
func (a *OriginAccount) Occupancy() int64 {
	n := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	var result int64
	for origin, c := range a.counts {
		shared := a.broker.originCounts[origin]
		ready := a.ready(origin, c, shared, n)
		result += int64(c.leased + ready)
	}
	return result
}
func (a *OriginAccount) Metrics() map[string]int64 {
	n := a.ceiling()
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	var leased, ready int64
	for origin, c := range a.counts {
		leased += int64(c.leased)
		shared := a.broker.originCounts[origin]
		ready += int64(a.ready(origin, c, shared, n))
	}
	return map[string]int64{"origin_outstanding": int64(len(a.owners)), "origin_executing": leased, "admission_ready": ready, "origin_deferred_total": a.deferred}
}
func (a *OriginAccount) Close() {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed {
		return
	}
	for id := range a.owners {
		a.remove(id)
	}
	a.closed = true
	delete(a.broker.originAccounts, a.key)
}

// SetPaused releases only idle publication credits. Already leased deliveries
// keep their shared ownership until their existing completion/release boundary.
func (a *OriginAccount) SetPaused(paused bool) {
	a.broker.originMu.Lock()
	defer a.broker.originMu.Unlock()
	if a.closed || a.paused == paused {
		return
	}
	for origin, c := range a.counts {
		shared := originCount(a.broker.originCounts, origin)
		local := originCount(a.local, origin)
		delta := c.owned - c.leased
		if paused {
			shared.owned -= delta
			local.owned -= delta
		} else {
			shared.owned += delta
			local.owned += delta
		}
		pruneOriginCounts(a.local, origin)
		pruneOriginCounts(a.broker.originCounts, origin)
	}
	a.paused = paused
	a.changed()
}
func (a *OriginAccount) ready(origin string, c, shared *originCounts, n int) int {
	if a.paused {
		return 0
	}
	leased := 0
	if shared != nil {
		leased = shared.leased
	}
	localLeased := 0
	if local := a.local[origin]; local != nil {
		localLeased = local.leased
	}
	return max(0, min(c.owned-c.leased, a.limit-localLeased, n-leased))
}

func pruneOriginCounts(m map[string]*originCounts, origin string) {
	if c := m[origin]; c != nil && c.owned == 0 && c.leased == 0 {
		delete(m, origin)
	}
}
