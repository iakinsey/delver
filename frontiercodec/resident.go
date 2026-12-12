package frontiercodec

// ResidentShard is a different scheduling primitive: an owner loop maintains
// origin queues and priority heaps in RAM. The engine records synchronous
// mutations and recovery receipts, but is never queried by Select. It is not
// registered as an application resource. Heads are hints, not fetch permission;
// worker integration must load the request and apply all existing policy gates.
import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/RaduBerinde/btreemap"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/site"
	"math"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/iakinsey/delver/protection"
)

const residentMaxChange = 124

type ResidentChange struct {
	SiteReward       *residentReward         `json:"site_reward,omitempty"`
	Outcome          *residentOutcomeReceipt `json:"outcome,omitempty"`
	Origin           *ResidentOriginChange   `json:"origin_state,omitempty"`
	Row              Pending
	State            string
	Candidate        *frontiermodel.Candidate `json:"candidate,omitempty"`
	ExpectedRevision *uint64                  `json:"expected_revision,omitempty"`
}
type residentSlot struct {
	id       int64
	owner    *residentOrigin
	order    residentSlotOrder
	position [4]int32
}
type residentQueue struct {
	strategy int
	rows     []*residentSlot
}

func (q residentQueue) Len() int { return len(q.rows) }
func (q residentQueue) Less(i, j int) bool {
	a, b := q.rows[i], q.rows[j]
	if n := compareResidentSlots(a, b, q.strategy); n != 0 {
		return n < 0
	}
	return a.id < b.id
}
func (q residentQueue) Swap(i, j int) {
	q.rows[i], q.rows[j] = q.rows[j], q.rows[i]
	q.rows[i].position[q.strategy] = int32(i)
	q.rows[j].position[q.strategy] = int32(j)
}
func (q *residentQueue) Push(x interface{}) {
	r := x.(*residentSlot)
	r.position[q.strategy] = int32(len(q.rows))
	q.rows = append(q.rows, r)
}
func (q *residentQueue) Pop() interface{} {
	n := len(q.rows) - 1
	r := q.rows[n]
	q.rows[n] = nil
	q.rows = q.rows[:n]
	r.position[q.strategy] = -1
	return r
}

type residentOrigin struct {
	siteHeadKey  string
	origin, site string
	hash         []byte
	class        int
	queues       [4]residentQueue
	position     [4]int
	parked       [4]bool
}
type residentHeads struct {
	strategy int
	rows     []*residentOrigin
}

func (h residentHeads) Len() int { return len(h.rows) }
func (h residentHeads) Less(i, j int) bool {
	a, b := h.rows[i], h.rows[j]
	x, y := a.queues[h.strategy].rows[0], b.queues[h.strategy].rows[0]
	if n := compareResidentSlots(x, y, h.strategy); n != 0 {
		return n < 0
	}
	return bytes.Compare(a.hash, b.hash) < 0
}
func (h residentHeads) Swap(i, j int) {
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.rows[i].position[h.strategy] = i
	h.rows[j].position[h.strategy] = j
}
func (h *residentHeads) Push(v interface{}) {
	o := v.(*residentOrigin)
	o.position[h.strategy] = len(h.rows)
	h.rows = append(h.rows, o)
}
func (h *residentHeads) Pop() interface{} {
	n := len(h.rows) - 1
	o := h.rows[n]
	h.rows[n] = nil
	h.rows = h.rows[:n]
	o.position[h.strategy] = -1
	return o
}

type residentState struct {
	siteRewards     map[string]residentSiteReward
	pendingIDs      *btreemap.BTreeMap[residentPendingKey, int64]
	siteHeads       [4]*btreemap.BTreeMap[string, *residentOrigin]
	originStatus    map[string]ResidentOriginStatus
	originDeadlines map[string]*residentOriginDeadline
	originDue       residentOriginDeadlines
	inFlightOrigins map[string]bool
	requests        map[int64]residentRequestState
	requestIDs      map[string]int64
	credit          int64
	holding         bool
	recovery        map[int64]*residentRecovery
	recoveryHeads   [2]residentRecoveryHeap
	slots           map[int64]*residentSlot
	origins         map[string]*residentOrigin
	heads           [4][4]residentHeads
	parked          [4][4]map[string]*residentOrigin
	epoch           uint64
	bytes, maxBytes int64
	memory          *ResidentMemory
}

func newResidentState(budget int64, pool *ResidentMemory) *residentState {
	if pool == nil {
		pool = NewResidentMemory(budget)
	}
	s := &residentState{siteRewards: map[string]residentSiteReward{}, pendingIDs: newResidentPendingDirectory(), siteHeads: newResidentSiteHeads(), originStatus: map[string]ResidentOriginStatus{}, originDeadlines: map[string]*residentOriginDeadline{}, inFlightOrigins: map[string]bool{}, recovery: map[int64]*residentRecovery{}, slots: map[int64]*residentSlot{}, origins: map[string]*residentOrigin{}, maxBytes: budget, memory: pool}
	for c := 0; c < 4; c++ {
		for k := 0; k < 4; k++ {
			s.heads[c][k].strategy = k
			s.parked[c][k] = map[string]*residentOrigin{}
		}
	}
	return s
}
func residentStrategy(s string) int               { return strings.Index("bdht", s) }
func originClass(origin string, class int) string { return fmt.Sprintf("%d\x00%s", class, origin) }
func slotBytes(s *residentSlot) int64 {
	// Include heap/map ownership overhead as before; encoded legacy keys are
	// charged only for the primitive fixture path that actually retains them.
	n := int64(unsafe.Sizeof(*s)) + 24
	if s.order.raw != nil {
		n += int64(unsafe.Sizeof(*s.order.raw))
		for _, key := range s.order.raw {
			n += int64(len(key))
		}
	}
	return n
}
func (s *residentState) remove(id int64) {
	if current, ok := s.requests[id]; ok {
		charge := residentRequestBytes(current)
		s.pendingIDs.Delete(current.key())
		key := current.Site
		entry := s.siteRewards[key]
		entry.references--
		s.siteRewards[key] = entry
		delete(s.requests, id)
		delete(s.requestIDs, current.URI)
		s.bytes -= charge
		s.releaseMemory(charge)
	}
	s.removeRecovery(id)
	r := s.slots[id]
	if r == nil {
		return
	}
	o := s.origins[originClass(r.owner.origin, r.owner.class)]
	for k := 0; k < 4; k++ {
		q := &o.queues[k]
		if r.position[k] >= 0 {
			heap.Remove(q, int(r.position[k]))
			h := &s.heads[r.owner.class][k]
			if o.position[k] >= 0 {
				if q.Len() == 0 {
					heap.Remove(h, o.position[k])
				} else {
					heap.Fix(h, o.position[k])
				}
			}
			if q.Len() == 0 {
				if k == 2 {
					s.forgetSiteHead(o)
				}
				delete(s.parked[r.owner.class][k], o.origin)
				o.parked[k] = false
			}
		}
	}
	delete(s.slots, id)
	s.bytes -= slotBytes(r)
	s.releaseMemory(slotBytes(r))
	empty := true
	for k := 0; k < 4; k++ {
		empty = empty && o.queues[k].Len() == 0
	}
	if empty {
		s.forgetSiteHead(o)
		delete(s.origins, originClass(r.owner.origin, r.owner.class))
		s.bytes -= int64(512 + 2*len(o.origin) + 2*len(o.site))
		s.releaseMemory(int64(512 + 2*len(o.origin) + 2*len(o.site)))
	} else {
		s.rememberSiteHead(o)
	}
}
func (s *residentState) apply(c ResidentChange) error {
	if err := s.applyOrigin(c.Origin); err != nil {
		return err
	}
	s.remove(c.Row.ID)
	if s.requests != nil && residentHasActiveRequest(c) {
		if err := s.ensureReward(c.Row.Site, c.SiteReward); err != nil {
			return err
		}
		if c.Candidate == nil {
			return errors.New("request owner requires complete active request metadata")
		}
		version := uint64(0)
		if c.ExpectedRevision != nil {
			version = *c.ExpectedRevision
		}
		current := ResidentCurrent{Record: CandidateRecord{ID: c.Row.ID, Candidate: *c.Candidate, TrapExcluded: c.State == "pending" && !c.Row.Queued}, Revision: version}
		current.Record.Candidate.Request.URI = c.Row.URI
		if err := s.insertRequest(current); err != nil {
			return err
		}
	}
	if c.State == "reserved" || c.State == "retry_wait" {
		if c.Candidate == nil {
			return errors.New("recovery state requires typed request metadata")
		}
		kind := 0
		stamp := c.Candidate.Sequence
		if c.State == "retry_wait" {
			kind = 1
			stamp = c.Candidate.NextAttempt
		}
		return s.insertRecovery(&residentRecovery{id: c.Row.ID, origin: c.Row.Origin, site: c.Row.Site, stamp: stamp, kind: kind, position: -1, depth: uint64(c.Candidate.Request.Depth), retry: c.Candidate.Request.Attempt > 0})
	}
	if c.State != "pending" || !c.Row.Queued {
		return nil
	}
	r := &residentSlot{id: c.Row.ID, owner: &residentOrigin{origin: c.Row.Origin, site: c.Row.Site, class: c.Row.Class}, position: [4]int32{-1, -1, -1, -1}}
	var err error
	r.order, err = makeResidentSlotOrder(c)
	if err != nil {
		return err
	}
	// Fresh and retry streams retain exactly their captured ordering keys.
	// No inference from hostname appearance substitutes another traversal.
	return s.insert(r)
}
func (s *residentState) insert(r *residentSlot) error {
	o := s.origins[originClass(r.owner.origin, r.owner.class)]
	if o != nil {
		for k := range o.queues {
			if r.order.has(k) && o.queues[k].Len() >= math.MaxInt32 {
				return errors.New("resident origin heap position capacity exhausted")
			}
		}
	}
	charge := slotBytes(r)
	if o == nil {
		charge += int64(512 + 2*len(r.owner.origin) + 2*len(r.owner.site))
	}
	if !s.takeMemory(charge) {
		return errors.New("shared resident working memory exhausted")
	}
	if o == nil {
		o = &residentOrigin{origin: r.owner.origin, site: r.owner.site, hash: originID(r.owner.origin), class: r.owner.class, position: [4]int{-1, -1, -1, -1}}
		for k := 0; k < 4; k++ {
			o.queues[k].strategy = k
		}
		s.origins[originClass(r.owner.origin, r.owner.class)] = o
		s.bytes += int64(512 + 2*len(o.origin) + 2*len(o.site))
	}
	// Intern origin/site strings once instead of duplicating them per URL.
	r.owner = o
	s.slots[r.id] = r
	s.bytes += slotBytes(r)
	for k := 0; k < 4; k++ {
		if !r.order.has(k) {
			continue
		}
		heap.Push(&o.queues[k], r)
		h := &s.heads[r.owner.class][k]
		if o.position[k] < 0 {
			if !o.parked[k] {
				heap.Push(h, o)
			}
		} else {
			heap.Fix(h, o.position[k])
		}
	}
	s.rememberSiteHead(o)
	if s.bytes > s.maxBytes {
		return errors.New("resident active-state memory budget exceeded")
	}
	return nil
}
func validateResidentChange(c ResidentChange) error {
	if c.SiteReward != nil && (math.IsNaN(c.SiteReward.Value) || math.IsInf(c.SiteReward.Value, 0)) {
		return errors.New("nonfinite resident reward event")
	}

	if err := validateResidentOutcome(c); err != nil {
		return err
	}
	if err := validateResidentOrigin(c); err != nil {
		return err
	}
	canonical, err := frontiermodel.Normalize(c.Row.URI, "")
	if err != nil || canonical != c.Row.URI {
		return errors.New("resident change has a noncanonical URL")
	}
	parsed, err := url.Parse(c.Row.URI)
	if err != nil || parsed.Scheme+"://"+parsed.Host != c.Row.Origin || site.Key(c.Row.URI) != c.Row.Site {
		return errors.New("resident origin/site differs from canonical identity")
	}
	if c.Row.ID <= 0 || c.Row.Class < 0 || c.Row.Class > 3 || c.Row.URI == "" || c.Row.Origin == "" || c.Row.Site == "" {
		return errors.New("resident change lacks stable identity")
	}
	if c.State == "pending" {
		required := "bdh"
		if c.Row.Class >= 2 {
			required = "t"
		}
		if len(c.Row.Orders) != len(required) {
			return errors.New("resident traversal keys differ from stream")
		}
		for _, name := range required {
			key := c.Row.Orders[string(name)]
			if len(key) == 0 || len(key) > 1024 {
				return errors.New("invalid resident traversal key")
			}
		}
	}
	if (c.State == "reserved" || c.State == "retry_wait") && c.Candidate == nil {
		return errors.New("recovery state requires typed request metadata")
	}
	if c.Candidate != nil {
		if c.State == "retry_wait" && c.Candidate.NextAttempt <= 0 {
			return errors.New("retry state requires a durable deadline")
		}
		candidate := *c.Candidate
		if candidate.Request.URI != "" && candidate.Request.URI != c.Row.URI {
			return errors.New("resident candidate contains a conflicting request URL")
		}
		candidate.Request.URI = c.Row.URI
		if residentMetadataState(candidate) != c.State {
			return errors.New("resident request metadata differs from lifecycle event")
		}
		row, err := CandidatePending(CandidateRecord{ID: c.Row.ID, Candidate: candidate})
		if err != nil {
			return err
		}
		if row.Origin != c.Row.Origin || row.Site != c.Row.Site || row.Class != c.Row.Class || row.Generation != c.Row.Generation || !equalOrders(row.Orders, c.Row.Orders) {
			return errors.New("resident request metadata differs from ordering/identity")
		}
	}
	switch c.State {
	case "pending", "reserved", "dispatched", "retry_wait", "trap_parked", "terminal", "deleted":
	default:
		return errors.New("unsupported resident lifecycle state")
	}
	return nil
}

type residentQuery struct {
	rewardSite             string
	rewardUpdate           *residentReward
	fullCandidates         bool
	originCapacity         func(string) (int, error)
	exportPending          bool
	exportAfter            residentPendingKey
	startupCounts          bool
	afterSite              string
	origin                 string
	now                    int64
	requestID              int64
	requestURI             string
	recovery               int
	until                  int64
	strategy, class, limit int
	epoch                  uint64
	admit                  func(string) bool
	done                   chan residentAnswer
}
type residentAnswer struct {
	reward      *residentReward
	selection   *residentRequestSelection
	requests    []residentRequestState
	changed     <-chan struct{}
	sites       map[string]int64
	maxSequence uint64
	origin      *ResidentOriginStatus
	request     *residentRequestState
	heads       []Head
	err         error
}
type residentWrite struct {
	// Internal accounting only; runs once after a fresh durable owner transition.
	onCommitted   func()
	knownVersions map[int64]uint64
	knownOrigins  map[string]uint64
	consumption   *ResidentMailboxConsumption
	ctx           context.Context
	id            string
	changes       []ResidentChange
	done          chan residentWriteResult
}

// A failed synchronous commit may already be durable. Callers must not
// acknowledge it or release capacity until owner recovery resolves it.
type residentDurabilityError struct{ err error }

func (e *residentDurabilityError) Error() string { return e.err.Error() }
func (e *residentDurabilityError) Unwrap() error { return e.err }

type residentWriteResult struct {
	sequence uint64
	err      error
}
type residentCommit struct {
	call      residentWrite
	sequence  uint64
	err       error
	replayed  bool
	uncertain bool
}
type ResidentShard struct {
	policy       *protection.Policy
	requestOwner bool
	gate         sync.RWMutex
	closed       bool
	closeOnce    sync.Once
	ownerEngine  Engine
	queries      chan residentQuery
	writes       chan residentWrite
	stop         chan chan struct{}
	done         chan struct{}
}

// OpenResidentShard binds recovery to one immutable, independently verified
// captured baseline. Production checkpoint replacement and cold-request
// prefetch are deliberately not implemented by this screening primitive.
func OpenResidentShard(ctx context.Context, e Engine, source string, initial []ResidentChange, budget int64, policy *protection.Policy, pools ...*ResidentMemory) (*ResidentShard, error) {
	return openResidentShard(ctx, e, source, initial, budget, policy, false, pools...)
}

func openResidentShard(ctx context.Context, e Engine, source string, initial []ResidentChange, budget int64, policy *protection.Policy, requests bool, pools ...*ResidentMemory) (*ResidentShard, error) {
	if e == nil || policy == nil || len(source) != 64 || budget < 1<<20 {
		return nil, errors.New("resident engine, protection, source digest and bounded memory required")
	}
	if _, err := hex.DecodeString(source); err != nil {
		return nil, err
	}
	initial = append([]ResidentChange(nil), initial...)
	SortResidentInitial(initial)
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	var lastID int64
	if len(pools) > 1 {
		return nil, errors.New("one shared resident budget required")
	}
	var pool *ResidentMemory
	if len(pools) == 1 {
		pool = pools[0]
	}
	if pool != nil && pool.Capacity() != budget {
		return nil, errors.New("shared resident budget differs from declared total")
	}
	state := newResidentState(budget, pool)
	var identityView ReadView
	if requests {
		state.requests = map[int64]residentRequestState{}
		state.requestIDs = map[string]int64{}
		provider, ok := e.(Snapshotter)
		if !ok {
			return nil, errors.New("request owner bootstrap requires committed identity snapshot")
		}
		var err error
		identityView, err = provider.ReadView(ctx)
		if err != nil {
			return nil, err
		}
		defer identityView.Close()
	}
	opened := false
	defer func() {
		if !opened {
			state.memory.release(state.bytes)
		}
	}()
	for _, c := range initial {
		if c.Row.ID == lastID {
			return nil, errors.New("duplicate resident baseline identity")
		}
		lastID = c.Row.ID
		if requests {
			raw, err := identityView.Get(ctx, residentRecordKey(c.Row.ID))
			if err != nil {
				return nil, fmt.Errorf("active identity was not durably imported: %w", err)
			}
			var identity Pending
			if err = json.Unmarshal(raw, &identity); err != nil {
				return nil, err
			}
			if identity.ID != c.Row.ID || identity.URI != c.Row.URI {
				return nil, errors.New("active identity differs from imported cold identity")
			}
			if _, err = identityView.Get(ctx, append(residentExactPrefix(c.Row.URI), number(uint64(c.Row.ID))...)); err != nil {
				return nil, fmt.Errorf("active exact identity was not durably imported: %w", err)
			}
		}
		if len(c.Row.Payload) > 0 && !bytes.Equal(bytes.TrimSpace(c.Row.Payload), []byte("null")) {
			if c.Candidate != nil {
				return nil, errors.New("ambiguous resident baseline metadata")
			}
			candidate, err := ValidateResidentRecord(c.Row)
			if err != nil {
				return nil, err
			}
			c.Candidate = &candidate
		}
		c.Row.Payload = nil
		if err := encoder.Encode(c); err != nil {
			return nil, err
		}
		if err := validateResidentChange(c); err != nil {
			return nil, err
		}
		if err := policy.Check(c.Row.URI); err != nil {
			return nil, err
		}
		if err := state.apply(c); err != nil {
			return nil, err
		}
	}
	binding, err := json.Marshal(struct {
		Format         int
		Source, Active string
	}{residentJournalVersion, source, hex.EncodeToString(hash.Sum(nil))})
	if err != nil {
		return nil, err
	}
	marker := []byte("resident/source")
	old, err := e.Get(ctx, marker)
	if errors.Is(err, ErrNotFound) {
		if err = e.Commit(ctx, []Mutation{{Record: Record{marker, binding}}}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if !bytes.Equal(old, binding) {
		return nil, errors.New("resident recovery baseline changed")
	}
	var after []byte
	var sequence uint64
	for {
		rows, err := e.Scan(ctx, []byte("resident/journal/"), after, 128)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			entry, err := decodeResidentJournal(row.Value)
			if err != nil {
				return nil, err
			}
			if entry.Sequence != sequence+1 {
				return nil, errors.New("resident journal gap")
			}
			for _, c := range entry.Changes {
				if err = validateResidentChange(c); err != nil {
					return nil, err
				}
				if err = policy.Check(c.Row.URI); err != nil {
					return nil, err
				}
				if err = state.apply(c); err != nil {
					return nil, err
				}
				if current, ok := state.requests[c.Row.ID]; ok {
					current.Revision = entry.Sequence
					state.requests[c.Row.ID] = current
				}
			}
			for _, change := range entry.Changes {
				if change.Origin != nil {
					status := state.originStatus[change.Origin.Origin]
					status.Revision = entry.Sequence
					state.originStatus[change.Origin.Origin] = status
				}
			}
			state.releaseInactiveRewards(entry.Changes)
			sequence = entry.Sequence
			after = bytes.Clone(row.Key)
		}
		if len(rows) < 128 {
			break
		}
	}
	if requests {
		// Startup is the only bulk cold reward read. Replay has already built the
		// active set, so terminal history never populates the resident directory.
		for key, entry := range state.siteRewards {
			if entry.references == 0 {
				state.releaseInactiveRewards([]ResidentChange{{Row: Pending{Site: key}}})
				continue
			}
			reward, err := readResidentReward(ctx, identityView, key)
			if err != nil {
				return nil, err
			}
			if err = state.ensureReward(key, &reward); err != nil {
				return nil, err
			}
		}
	}
	r := &ResidentShard{policy: policy, requestOwner: requests, ownerEngine: e, queries: make(chan residentQuery), writes: make(chan residentWrite, 128), stop: make(chan chan struct{}), done: make(chan struct{})}
	opened = true
	go r.run(e, policy, state, sequence)
	return r, nil
}
func (r *ResidentShard) Select(ctx context.Context, strategy string, class, limit int, epoch uint64, admit func(string) bool) ([]Head, error) {
	return r.SelectAt(ctx, strategy, class, limit, epoch, time.Now().UnixNano(), admit)
}
func (r *ResidentShard) SelectAt(ctx context.Context, strategy string, class, limit int, epoch uint64, now int64, admit func(string) bool) ([]Head, error) {
	return r.SelectAfterAt(ctx, strategy, "", class, limit, epoch, now, admit)
}
func (r *ResidentShard) SelectAfterAt(ctx context.Context, strategy, afterSite string, class, limit int, epoch uint64, now int64, admit func(string) bool) ([]Head, error) {
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return nil, err
	}
	k := residentStrategy(strategy)
	if len(strategy) != 1 || k < 0 || class < 0 || class > 3 || limit < 1 || limit > 128 || admit == nil {
		return nil, errorsLimit
	}
	q := residentQuery{afterSite: afterSite, now: now, strategy: k, class: class, limit: limit, epoch: epoch, admit: admit, done: make(chan residentAnswer, 1)}
	return r.queryResident(ctx, q)
}
func (r *ResidentShard) queryResident(ctx context.Context, q residentQuery) ([]Head, error) {
	answer, err := r.answerResident(ctx, q)
	return answer.heads, err
}
func (r *ResidentShard) answerResident(ctx context.Context, q residentQuery) (residentAnswer, error) {
	r.gate.RLock()
	if r.closed {
		r.gate.RUnlock()
		return residentAnswer{}, errors.New("resident owner closed")
	}
	select {
	case r.queries <- q:
		r.gate.RUnlock()
	case <-r.done:
		r.gate.RUnlock()
		return residentAnswer{}, errors.New("resident owner closed")
	case <-ctx.Done():
		r.gate.RUnlock()
		return residentAnswer{}, ctx.Err()
	}
	select {
	case a := <-q.done:
		return a, a.err
	case <-ctx.Done():
		return residentAnswer{}, ctx.Err()
	}
}
func (r *ResidentShard) Apply(ctx context.Context, id string, changes []ResidentChange) error {
	_, err := r.ApplyRevision(ctx, id, changes)
	return err
}

// ApplyRevision returns the committed operation revision. Callers carry this
// version with the in-flight request instead of rereading cold metadata after
// each acknowledgment. A replay returns its original revision, never a newer one.
func (r *ResidentShard) ApplyRevision(ctx context.Context, id string, changes []ResidentChange) (uint64, error) {
	return r.applyRevision(ctx, id, changes, nil)
}

func (r *ResidentShard) ApplyFromMailbox(ctx context.Context, id string, change ResidentChange, consumption *ResidentMailboxConsumption) (uint64, error) {
	if consumption == nil || consumption.mailbox == nil || change.Row.ID != consumption.cursor.Target || change.ExpectedRevision == nil {
		return 0, errors.New("mailbox effect requires the exact target and request revision")
	}
	a, ok := r.ownerEngine.(*residentOwnerEngine)
	b, bok := consumption.mailbox.engine.(*residentOwnerEngine)
	if !ok || !bok || a.lab != b.lab || a.owner != b.owner {
		return 0, ErrStaleOwner
	}
	copy := *consumption
	copy.references = append([]string(nil), consumption.references...)
	return r.applyRevision(ctx, id, []ResidentChange{change}, &copy)
}
func (r *ResidentShard) applyRevision(ctx context.Context, id string, changes []ResidentChange, consumption *ResidentMailboxConsumption) (uint64, error) {
	return r.applyRevisionCommitted(ctx, id, changes, consumption, nil)
}

func (r *ResidentShard) applyRevisionCommitted(ctx context.Context, id string, changes []ResidentChange, consumption *ResidentMailboxConsumption, onCommitted func()) (uint64, error) {
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return 0, err
	}
	if id == "" || len(changes) < 1 || len(changes) > residentMaxChange {
		return 0, errorsLimit
	}
	changes = append([]ResidentChange(nil), changes...)
	for _, change := range changes {
		if change.Outcome != nil && (len(changes) != 1 || consumption != nil) {
			return 0, errors.New("outcome delivery requires one owned request transition")
		}
	}
	seen := map[int64]bool{}
	for i := range changes {
		c := &changes[i]
		if seen[c.Row.ID] {
			return 0, errors.New("duplicate identity in resident mutation")
		}
		seen[c.Row.ID] = true
		if len(c.Row.Payload) > 0 && !bytes.Equal(bytes.TrimSpace(c.Row.Payload), []byte("null")) {
			candidate, err := ValidateResidentRecord(c.Row)
			if err != nil {
				return 0, err
			}
			if c.Candidate != nil {
				return 0, errors.New("ambiguous resident request metadata")
			}
			c.Candidate = &candidate
		}
		if err := validateResidentChange(*c); err != nil {
			return 0, err
		}
		if r.requestOwner && c.State != "terminal" && c.State != "deleted" && c.Candidate == nil {
			return 0, errors.New("request owner requires complete active request metadata")
		}
	}
	copyChanges := make([]ResidentChange, len(changes))
	for i, c := range changes {
		// Cold request records remain with their existing owner. This journal
		// contains scheduling metadata only, never arbitrary payload copies.
		c.Row.Payload = nil
		raw, err := json.Marshal(c)
		if err != nil {
			return 0, err
		}
		if err = json.Unmarshal(raw, &copyChanges[i]); err != nil {
			return 0, err
		}
	}
	r.gate.RLock()
	if r.closed {
		r.gate.RUnlock()
		return 0, errors.New("resident owner closed")
	}
	call := residentWrite{onCommitted: onCommitted, ctx: ctx, id: id, changes: copyChanges, done: make(chan residentWriteResult, 1), consumption: consumption}
	select {
	case r.writes <- call:
		r.gate.RUnlock()
	case <-r.done:
		r.gate.RUnlock()
		return 0, errors.New("resident owner closed")
	case <-ctx.Done():
		r.gate.RUnlock()
		return 0, ctx.Err()
	}
	result := <-call.done
	return result.sequence, result.err
}
func (r *ResidentShard) Close() {
	r.closeOnce.Do(func() {
		r.gate.Lock()
		r.closed = true
		r.gate.Unlock()
		ack := make(chan struct{})
		select {
		case r.stop <- ack:
			<-ack
		case <-r.done:
		}
	})
}
func (r *ResidentShard) run(e Engine, p *protection.Policy, s *residentState, sequence uint64) {
	defer close(r.done)
	defer func() { s.memory.release(s.bytes + s.credit) }()
	commits := make(chan residentCommit, 1)
	var inFlight bool
	var transitionDone chan struct{}
	var fenced error
	var stopping chan struct{}
	var held []*residentSlot
	var heldRecovery []*residentRecovery
	var heldRequests []residentRequestState
	for {
		if stopping != nil && !inFlight {
			for {
				select {
				case c := <-r.writes:
					c.done <- residentWriteResult{err: errors.New("resident owner closed")}
				default:
					close(stopping)
					return
				}
			}
		}
		writes := r.writes
		if inFlight || stopping != nil {
			writes = nil
		}
		select {
		case q := <-r.queries:
			if fenced != nil {
				q.done <- residentAnswer{err: fenced}
				continue
			}
			if q.rewardSite != "" {
				if q.rewardUpdate != nil && inFlight {
					q.done <- residentAnswer{err: ErrReadChanged, changed: transitionDone}
					continue
				}
				entry, ok := s.siteRewards[q.rewardSite]
				if !ok {
					q.done <- residentAnswer{err: ErrNotFound}
					continue
				}
				if q.rewardUpdate != nil {
					if err := s.ensureReward(q.rewardSite, q.rewardUpdate); err != nil {
						q.done <- residentAnswer{err: err}
						continue
					}
					entry = s.siteRewards[q.rewardSite]
				}
				value := entry.reward
				q.done <- residentAnswer{reward: &value}
				continue
			}
			if q.exportPending {
				q.done <- residentAnswer{requests: s.pendingRecords(q.exportAfter, q.limit)}
				continue
			}
			if q.startupCounts {
				counts := map[string]int64{}
				var maximum uint64
				for _, current := range s.requests {
					counts[current.Site]++
					maximum = max(maximum, uint64(current.Sequence))
				}
				q.done <- residentAnswer{sites: counts, maxSequence: maximum}
				continue
			}
			if q.origin != "" {
				if s.inFlightOrigins[q.origin] {
					q.done <- residentAnswer{err: ErrReadChanged, changed: transitionDone}
				} else {
					status := s.originStatus[q.origin]
					status.Origin = q.origin
					q.done <- residentAnswer{origin: &status}
				}
				continue
			}
			if q.requestID != 0 || q.requestURI != "" {
				if q.requestURI != "" {
					q.requestID = s.requestIDs[q.requestURI]
				}
				if s.requests == nil {
					q.done <- residentAnswer{err: errors.New("scheduling primitive does not own full requests")}
				} else if current, ok := s.requests[q.requestID]; ok {
					copy := current
					q.done <- residentAnswer{request: &copy}
				} else {
					err := ErrNotFound
					for _, held := range heldRequests {
						if held.ID == q.requestID || q.requestURI != "" && held.URI == q.requestURI {
							err = ErrReadChanged
							break
						}
					}
					q.done <- residentAnswer{err: err, changed: transitionDone}
				}
				continue
			}
			if q.recovery != 0 {
				if q.fullCandidates {
					selection := residentRequestSelection{}
					var selectionErr error
					for _, head := range s.recoveryHints(q.recovery-1, q.limit, q.until) {
						current, ok := s.requests[head.ID]
						r := s.recovery[head.ID]
						if !ok || r == nil {
							selectionErr = errors.New("resident recovery head lacks authoritative state")
							break
						}
						selection.selected = append(selection.selected, residentReadyRequest{current: current, depth: r.depth, retry: r.retry, origin: r.origin})
					}
					selection.More = len(s.recoveryHeads[q.recovery-1]) > len(selection.selected)
					q.done <- residentAnswer{selection: &selection, err: selectionErr}
				} else {
					q.done <- residentAnswer{heads: s.recoveryHints(q.recovery-1, q.limit, q.until)}
				}
				continue
			}
			if q.epoch != s.epoch {
				for c := 0; c < 4; c++ {
					for k := 0; k < 4; k++ {
						for origin, o := range s.parked[c][k] {
							delete(s.parked[c][k], origin)
							o.parked[k] = false
							if s.origins[originClass(o.origin, o.class)] == o && o.queues[k].Len() > 0 && o.position[k] < 0 {
								heap.Push(&s.heads[c][k], o)
								if k == 2 {
									s.rememberSiteHead(o)
								}
							}
						}
					}
				}
				s.epoch = q.epoch
			}
			s.wakeDueOrigins(q.now)
			if q.fullCandidates {
				selection, err := s.selectRequests(q)
				q.done <- residentAnswer{selection: &selection, err: err}
				continue
			}
			if q.strategy == 2 {
				q.done <- residentAnswer{heads: s.selectSiteHeads(q)}
				continue
			}
			h := &s.heads[q.class][q.strategy]
			var popped []*residentOrigin
			var out []Head
			// At most128 origin visits per pass; busy prefixes remain parked
			// for this admission epoch instead of being decoded or revisited.
			visited := 0
			for h.Len() > 0 && len(out) < q.limit && visited < 128 {
				visited++
				o := heap.Pop(h).(*residentOrigin)
				if !s.inFlightOrigins[o.origin] && s.originStatus[o.origin].Until() <= q.now && q.admit(o.origin) {
					popped = append(popped, o)
					row := o.queues[q.strategy].rows[0]
					out = append(out, Head{ID: row.id, Origin: o.origin, Site: o.site, Order: row.orderKey(q.strategy)})
				} else {
					o.parked[q.strategy] = true
					s.parked[q.class][q.strategy][o.origin] = o
				}
			}
			for _, o := range popped {
				heap.Push(h, o)
			}
			q.done <- residentAnswer{heads: out}
		case call := <-writes:
			if fenced != nil {
				call.done <- residentWriteResult{err: fenced}
				continue
			}
			if err := call.ctx.Err(); err != nil {
				call.done <- residentWriteResult{err: err}
				continue
			}
			if sequence == ^uint64(0) {
				call.done <- residentWriteResult{err: errors.New("resident journal sequence exhausted")}
				continue
			}
			// The active directory is authoritative even when an imported cold
			// identity has not yet been projected. Reject aliases before fsync;
			// discovering a conflict after a successful commit is too late.
			var identityErr error
			call.knownVersions = make(map[int64]uint64, len(call.changes))
			call.knownOrigins = make(map[string]uint64)
			for _, change := range call.changes {
				if change.Origin != nil {
					call.knownOrigins[change.Origin.Origin] = s.originStatus[change.Origin.Origin].Revision
				}
				if current, ok := s.requests[change.Row.ID]; ok {
					if current.URI != change.Row.URI {
						identityErr = errors.New("resident mutation remapped an active identity")
						break
					}
					call.knownVersions[change.Row.ID] = current.Revision
				}
				if id, ok := s.requestIDs[change.Row.URI]; ok && id != change.Row.ID {
					identityErr = errors.New("resident mutation aliased an active URL")
					break
				}
			}
			if identityErr != nil {
				call.done <- residentWriteResult{err: identityErr}
				continue
			}
			// Hold proposed IDs out of selection while their durable transition is in
			// flight. Other origins remain selectable during fsync. A write failure
			// fences the owner; it cannot acknowledge or invent a rollback state.
			held = nil
			heldRecovery = nil
			heldRequests = nil
			beforeBytes := s.bytes
			s.holding = true
			for _, c := range call.changes {
				if current, ok := s.requests[c.Row.ID]; ok {
					heldRequests = append(heldRequests, current)
				}
				if old := s.recovery[c.Row.ID]; old != nil {
					heldRecovery = append(heldRecovery, old)
				}
				if old := s.slots[c.Row.ID]; old != nil {
					held = append(held, old)
				}
				s.remove(c.Row.ID)
			}
			s.holding = false
			s.credit = beforeBytes - s.bytes
			afterCharge := s.changeCharge(call.changes)
			if afterCharge > s.credit {
				extra := afterCharge - s.credit
				if !s.memory.take(extra) {
					restoreErr := s.restoreHeld(held, heldRecovery, heldRequests)
					s.releaseCredit()
					held = nil
					heldRecovery = nil
					heldRequests = nil
					if restoreErr != nil {
						fenced = restoreErr
					}
					call.done <- residentWriteResult{err: errors.New("resident mutation memory growth exceeds shared budget")}
					continue
				}
				s.credit += extra
			}
			for _, c := range call.changes {
				s.inFlightOrigins[c.Row.Origin] = true
			}
			transitionDone = make(chan struct{})
			inFlight = true
			go func(call residentWrite, seq uint64) { commits <- writeResidentJournal(e, p, call, seq) }(call, sequence+1)
		case commit := <-commits:
			inFlight = false
			for _, c := range commit.call.changes {
				delete(s.inFlightOrigins, c.Row.Origin)
				s.wakeOrigin(c.Row.Origin)
			}
			if commit.err != nil || commit.replayed {
				if commit.err != nil && commit.uncertain {
					fenced = commit.err
				} else {
					if err := s.restoreHeld(held, heldRecovery, heldRequests); err != nil {
						fenced = err
					}
				}
				s.releaseCredit()
				held = nil
				heldRecovery = nil
				heldRequests = nil
				responseErr := commit.err
				if responseErr != nil && commit.uncertain {
					responseErr = &residentDurabilityError{err: responseErr}
				}
				if responseErr == nil && fenced != nil {
					responseErr = &residentDurabilityError{err: fenced}
				}
				close(transitionDone)
				transitionDone = nil
				commit.call.done <- residentWriteResult{sequence: commit.sequence, err: responseErr}
				continue
			}
			held = nil
			heldRecovery = nil
			heldRequests = nil
			sequence = commit.sequence
			for _, c := range commit.call.changes {
				if err := s.apply(c); err != nil {
					fenced = err
					break
				}
				if c.Origin != nil {
					status := s.originStatus[c.Origin.Origin]
					status.Revision = sequence
					s.originStatus[c.Origin.Origin] = status
				}
				if current, ok := s.requests[c.Row.ID]; ok {
					current.Revision = sequence
					s.requests[c.Row.ID] = current
				}
			}
			s.releaseInactiveRewards(commit.call.changes)
			s.releaseCredit()
			close(transitionDone)
			transitionDone = nil
			if fenced == nil && commit.call.onCommitted != nil {
				commit.call.onCommitted()
			}
			var responseErr error
			if fenced != nil {
				responseErr = &residentDurabilityError{err: fenced}
			}
			commit.call.done <- residentWriteResult{sequence: commit.sequence, err: responseErr}
		case ack := <-r.stop:
			stopping = ack
		}
	}
}

// Stable ordering makes baseline construction independent of JSON object order.
func SortResidentInitial(rows []ResidentChange) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].Row.ID < rows[j].Row.ID })
}
