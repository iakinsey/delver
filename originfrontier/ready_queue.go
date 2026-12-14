package originfrontier

// Shard-owned resident scheduling implements the ordinary worker queue. The
// native backend supplies authoritative persistence and bounded refill; the
// standalone comparison fixtures can also exercise the scheduler in memory.
import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

type ReadyQueueOptions struct {
	MaxDispatches                   int64
	Retry                           *frontier.RetryPolicy // Existing HTTP retry policy; native integration only.
	Lifecycle                       *LifecyclePolicy      // Optional until all lifecycle migration paths are enabled.
	Traps                           *trap.Settings
	RepeatedPages                   *repetition.Settings // Existing policy, optional native evidence integration.
	NativeURLAccounting             bool                 // Private captured-data experiment; verified import runs before workers start.
	NativeSourceRouting             bool                 // Private source-durable discovery routing experiment.
	SynchronousGraph                bool                 // Existing purge-depth selection requires committed raw graph edges before child admission.
	PageMode                        bool
	Pages                           []pageBackend
	ColdEvents                      bool
	Backoff                         *OriginBackoff
	Layout                          *Layout
	Key                             string
	Strategy                        Strategy
	MaxPending                      int // Resident workbench budget; native durable cold work can exceed it.
	HistoryBytes                    int
	CacheBudgetMB                   int // Total database/family cache budget shared by physical shards.
	ResidentHeads                   bool
	Stores                          []originLedger
	CloseStores                     bool
	CaptureDerived                  bool
	MaxAttempts                     int
	Policy                          *protection.Policy
	Extensions, AllowedHostSuffixes []string
}
type readyRecord struct {
	work          Work
	msg           types.Message
	outputs       []types.Message
	leased, saved bool
	finishing     bool
	purged        bool
	release       func()
}
type readySurveyAdmission struct {
	admit func(context.Context, Work) (bool, error)
}
type readyCommand struct {
	pattern           string
	surveyExplore     bool
	migrationPosition int  // bounded source position; never persisted or sent to a worker
	recheckCompleted  bool // finite dedup uses authoritative lifecycle state
	hintObservation   *visitHintObservation
	cacheEpoch        uint64
	checkCacheEpoch   bool
	class             int
	origins           []string
	desired           int
	context           context.Context
	kind              string
	puts              []readyCommand
	work              Work
	msg               types.Message
	outputs           []types.Message
	availability      Availability
	success, explicit bool
	persisted         bool
	saved             bool
	release           func()
	reply             chan readyAnswer
	ids               []uint64
	rows              []StoredRequest
	match             func(string) bool
	cursor            uint64
}
type readyAnswer struct {
	cacheEpoch    uint64
	contentSketch []byte
	origins       []string
	work          *Work
	msg           types.Message
	outputs       []types.Message
	saved         bool
	counts        map[string]int64
	utility       float64
	releases      []func()
	added         int
	err           error
	puts          []readyCommand
	cursor        uint64
	done          bool
}
type cachedReadyHead struct {
	work    Work
	utility float64
}
type cachedReadyPage struct {
	heads   []cachedReadyHead
	classes [priorityClassCount][]cachedReadyHead
}
type readyOwner struct {
	policy   *protection.Policy
	pageMode bool
	pageID   string
	store    originLedger
	limit    int
	heads    atomic.Pointer[cachedReadyPage]
	commands chan readyCommand
	done     chan struct{}
}
type readyFailure struct{ err error }
type readyWait struct{ cancel context.CancelFunc }
type readyGate struct {
	acquire func(context.Context) (func(), error)
}
type readyOriginAdmission struct {
	ready func(Work) (bool, error)
	claim func(context.Context, Work) (bool, error)
}
type readyURLEligibility struct {
	check func(context.Context, string) (bool, error)
}
type readyDispatchAdmission struct {
	claim func(context.Context, Work) (bool, error)
}
type ReadyQueue struct {
	surveyAdmission           atomic.Pointer[readySurveyAdmission]
	dispatchAdmission         atomic.Pointer[readyDispatchAdmission]
	originAdmission           atomic.Pointer[readyOriginAdmission]
	urlEligibility            atomic.Pointer[readyURLEligibility]
	options                   ReadyQueueOptions
	owners                    []*readyOwner
	channel                   chan types.Message
	wake, stop, done, closed  chan struct{}
	started, stopping, paused atomic.Bool
	account                   atomic.Pointer[flow.OriginAccount]
	gate                      atomic.Pointer[readyGate]
	waiting                   atomic.Pointer[readyWait]
	controller                atomic.Pointer[flow.Controller]
	ready                     atomic.Int64
	localHostLimit            atomic.Int64
	refillDone                chan struct{}
	failure                   atomic.Pointer[readyFailure]
}

type readyRequestMetadata struct {
	BudgetPrepaid bool       `json:"budget_prepaid,omitempty"`
	SourceOrigins []int64    `json:"source_origins,omitempty"`
	PageSequence  int64      `json:"page_sequence,omitempty"`
	PageSlot      int        `json:"page_slot,omitempty"`
	Attempt       int        `json:"attempt,omitempty"`
	Generation    types.UUID `json:"frontier_generation,omitempty"`
}

func readyMessage(w Work, existing types.Message) types.Message {
	r := message.FetcherRequest{URI: w.URL, Origin: w.Source, ScopeRoot: w.Scope, Depth: w.Depth, Hops: w.Hops, RequestID: types.NewV4(), QueuedAt: time.Now().UnixNano()}
	if parsed, err := url.Parse(w.URL); err == nil {
		r.Host = parsed.Hostname()
		r.Protocol = types.ProtocolHTTP
	}
	if existing.ID != "" {
		var old message.FetcherRequest
		_ = json.Unmarshal(existing.Message, &old)
		if old.RequestID != "" {
			r.RequestID = old.RequestID
		}
		r.QueuedAt = old.QueuedAt
	}
	if existing.ID == "" {
		if w.MessageID != "" {
			existing.ID = w.MessageID
		} else {
			existing.ID = string(types.NewV4())
		}
	}
	if w.RequestID != "" {
		r.RequestID = types.UUID(w.RequestID)
	}
	if w.QueuedAt != 0 {
		r.QueuedAt = w.QueuedAt
	}
	if w.Extra != "" {
		var extra readyRequestMetadata
		if json.Unmarshal([]byte(w.Extra), &extra) == nil {
			r.Attempt = extra.Attempt
			r.FrontierGeneration = extra.Generation
		}
	}
	raw, _ := json.Marshal(r)
	if w.QueueAttempts > existing.Attempts {
		existing.Attempts = w.QueueAttempts
	}
	existing.LastError = w.LastError
	existing.MessageType = types.FetcherRequestType
	existing.Message = raw
	return existing
}
func cloneReadyMessage(m types.Message) types.Message {
	m.Message = append(json.RawMessage(nil), m.Message...)
	return m
}
func cloneReadyOutputs(in []types.Message) []types.Message {
	out := make([]types.Message, len(in))
	for i, m := range in {
		out[i] = cloneReadyMessage(m)
	}
	return out
}

func NewReadyQueueRAM(cores []*Core, options ReadyQueueOptions) (*ReadyQueue, error) {
	return newOriginReadyQueue(cores, options)
}

func newOriginReadyQueue(cores []*Core, options ReadyQueueOptions) (*ReadyQueue, error) {
	if options.Traps != nil {
		settings := *options.Traps
		if err := settings.Validate(); err != nil {
			return nil, err
		}
		if settings.Enabled && (!options.PageMode || options.SynchronousGraph && !options.NativeURLAccounting) {
			return nil, errors.New("trap event processing requires native page ownership")
		}
		options.Traps = &settings
	}

	if options.RepeatedPages != nil {
		settings := *options.RepeatedPages
		if err := settings.Validate(); err != nil {
			return nil, err
		}
		if settings.Mode != "off" && (!options.PageMode || options.SynchronousGraph && !options.NativeURLAccounting) {
			return nil, errors.New("repeated-page processing requires native accounting for synchronous graph writes")
		}
		options.RepeatedPages = &settings
	}

	if len(cores) != 1 && len(cores) != 2 && len(cores) != 4 && len(cores) != 8 {
		return nil, errors.New("unsupported owner count")
	}
	if len(options.Pages) != 0 && len(options.Pages) != len(cores) {
		return nil, errors.New("page shard count must match owners")
	}
	if len(options.Stores) != 0 && len(options.Stores) != len(cores) {
		return nil, errors.New("physical store count must match owners")
	}
	if options.Layout != nil {
		if err := options.Layout.Validate(); err != nil {
			return nil, err
		}
		if len(options.Layout.Shards) != len(cores) {
			return nil, ErrFenced
		}
	}
	if options.Retry != nil {
		policy := *options.Retry
		if err := policy.Validate(); err != nil {
			return nil, err
		}
		options.Retry = &policy
	}
	if options.Backoff != nil {
		if err := options.Backoff.Validate(); err != nil {
			return nil, err
		}
	}
	if options.MaxAttempts < 1 {
		options.MaxAttempts = 3
	}
	if options.Policy == nil || options.MaxPending < len(cores) {
		return nil, errors.New("protection and pending budget required")
	}
	switch options.Strategy {
	case BreadthFirst, DepthFirst, HostDiverse, Adaptive, TrapSurvey:
	default:
		return nil, errors.New("unsupported traversal")
	}
	if options.HistoryBytes > 0 {
		for _, c := range cores {
			if err := c.BoundHistory(options.HistoryBytes / len(cores)); err != nil {
				return nil, err
			}
		}
	}
	count := 0
	for _, c := range cores {
		count += c.Len()
	}
	if count > options.MaxPending {
		return nil, errors.New("captured pending budget exceeded")
	}
	q := &ReadyQueue{options: options, channel: make(chan types.Message), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}), closed: make(chan struct{})}
	spare := options.MaxPending - count
	if options.Retry != nil || options.RepeatedPages != nil && options.RepeatedPages.Mode == "deprioritize" {
		for _, c := range cores {
			if err := c.enableClasses(); err != nil {
				return nil, err
			}
		}
	}
	if options.Strategy == TrapSurvey {
		if options.Traps == nil || !options.Traps.Enabled || !options.Traps.Expanded.Enabled {
			return nil, errors.New("trap survey requires expanded trap detection")
		}
		for _, c := range cores {
			if err := c.enableSurvey(); err != nil {
				return nil, err
			}
			setCoreSurveyShare(c, options.Traps.Survey.Effective().ExplorationPercent)
		}
	}
	for i, c := range cores {

		o := &readyOwner{policy: options.Policy, commands: make(chan readyCommand, 32), done: make(chan struct{})}
		q.owners = append(q.owners, o)
		limit := c.Len() + spare/len(cores)
		if i < spare%len(cores) {
			limit++
		}
		o.limit = limit
		if len(options.Stores) > 0 {
			o.store = options.Stores[i]
		}
		if options.PageMode || len(options.Pages) > 0 {
			o.pageMode = true
			o.pageID = options.Key + ":" + strconv.Itoa(i)
			if options.Layout != nil {
				o.pageID = options.Layout.Shards[i].ID
			}
		}
		go o.run(c, options.Strategy, limit, options.MaxAttempts, options.ResidentHeads)
	}
	q.refillDone = make(chan struct{})
	go q.refill()
	go q.deliver()
	return q, nil
}
func (o *readyOwner) call(ctx context.Context, cmd readyCommand) readyAnswer {
	reply, err := o.submit(ctx, cmd)
	if err != nil {
		return readyAnswer{err: err}
	}
	// Once submitted, report whether the owner applied the bounded command.
	select {
	case result := <-reply:
		return result
	case <-o.done:
		return readyAnswer{err: ErrClosed}
	}
}

func (o *readyOwner) submit(ctx context.Context, cmd readyCommand) (<-chan readyAnswer, error) {
	cmd.reply = make(chan readyAnswer, 1)
	select {
	case o.commands <- cmd:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-o.done:
		return nil, ErrClosed
	}
	return cmd.reply, nil
}
func (o *readyOwner) run(c *Core, strategy Strategy, limit, maxAttempts int, residentHeads bool) {
	defer close(o.done)
	records := map[uint64]*readyRecord{}
	leasedURL := map[string]uint64{}
	leases := map[string]uint64{}
	completed, failed, purgedLeases := int64(0), int64(0), int64(0)
	cacheEpoch := uint64(0)
	// One physical-shard reader runs outside this owner. It can observe at
	// most one resident window completing before its restore command arrives.
	// This exact numeric ring fences stale reads without blocking selection on I/O.
	completedPageIDs := map[uint64]struct{}{}
	completedPageRing := make([]uint64, limit)
	completedPageTurn := 0
	rememberPageCompletion := func(id uint64) {
		if !o.pageMode {
			return
		}
		delete(completedPageIDs, completedPageRing[completedPageTurn])
		completedPageRing[completedPageTurn] = id
		completedPageIDs[id] = struct{}{}
		completedPageTurn = (completedPageTurn + 1) % limit
	}

	var content contentCardinality
	publish := func() {
		if !residentHeads {
			return
		}
		page := &cachedReadyPage{}
		fill := func(rows []Work) []cachedReadyHead {
			heads := make([]cachedReadyHead, len(rows))
			for i, w := range rows {
				heads[i] = cachedReadyHead{w, c.scores[w.Site]}
			}
			return heads
		}
		if c.classes != nil {
			for class := 0; class < priorityClassCount; class++ {
				rows, _ := c.PeekClass(strategy, 32, map[string]int{}, class, 1)
				page.classes[class] = fill(rows)
			}
		} else {
			rows, _ := c.Peek(strategy, 32, map[string]int{}, 1)
			page.heads = fill(rows)
		}

		o.heads.Store(page)
	}
	publish()
	cacheClock := make([]uint64, limit)
	cachePosition := 0
	for id := range c.entries {
		cacheClock[cachePosition] = id
		cachePosition = (cachePosition + 1) % limit
	}
	applyPut := func(cmd readyCommand) readyAnswer {
		a := readyAnswer{}
		w := cmd.work
		if cmd.persisted && w.State == 0 && c.history != nil {
			c.history.Pending(w)
			c.known = int(c.history.RetainedInsertions())
		}
		if _, ok := leasedURL[w.URL]; ok {
			return a
		}
		if w.State != 0 || w.ReadyAt > time.Now().UnixNano() {
			return a
		}
		if !cmd.persisted {
			var eligible bool
			w, eligible = c.autoWork(w, cmd.explicit)
			if !eligible {
				return a
			}
		}

		if cmd.kind == "restore" && o.store != nil {
			// Validate in the owner, not before enqueueing: a completed delivery may
			// have deleted this row while a background page was awaiting admission.
			restoreContext := cmd.context
			if restoreContext == nil {
				restoreContext = context.Background()
			}
			present, err := o.store.hasPendingMessage(restoreContext, w.ID, w.MessageID)
			if err != nil {
				a.err = err
				return a
			}
			if !present {
				return a
			}
		}
		if _, present := c.urls[w.URL]; !present && (o.store != nil || o.pageMode) && cmd.persisted {
			placed := false
			for n := 0; n < limit; n++ {
				id := cacheClock[cachePosition]
				cachePosition = (cachePosition + 1) % limit
				if c.Len()+len(leasedURL) >= limit && c.entries[id] == nil {
					continue
				}
				if c.entries[id] != nil {
					c.Remove(id)
					delete(records, id)
				}
				cacheClock[(cachePosition+limit-1)%limit] = w.ID
				placed = true
				break
			}
			if !placed {
				return a
			}
		}
		if _, present := c.urls[w.URL]; !present && c.Len()+len(leasedURL) >= limit {
			if !cmd.persisted {
				a.err = ErrColdStagingUnavailable
			}
			return a
		}
		added, err := c.Add(w)
		a.err = err
		if added {
			a.added = 1
			if cmd.msg.ID != "" {
				records[w.ID] = &readyRecord{work: w, msg: readyMessage(w, cmd.msg)}
			}
		}
		if e := records[w.ID]; e != nil && !e.leased {
			// A retry replays saved outputs; it does not refetch a better path.
			if e.saved {
				c.Remove(w.ID)
				_, a.err = c.Add(e.work)
			} else {
				e.work = c.entries[w.ID].work
				e.msg = readyMessage(e.work, e.msg)
			}
		}
		return a
	}
	for cmd := range o.commands {
		a := readyAnswer{}
		switch cmd.kind {
		case "purge_active", "verify_active":
			ids := []uint64{}
			for _, id := range leases {
				if id > cmd.cursor {
					ids = append(ids, id)
				}
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			a.done = len(ids) <= 128
			if len(ids) > 128 {
				ids = ids[:128]
			}
			for _, id := range ids {
				a.cursor = id
				e := records[id]
				if e == nil || e.purged {
					continue
				}
				row, drop, changed, err := cleanStoredRequest(StoredRequest{Work: e.work, Outputs: e.outputs, Saved: e.saved}, cmd.match)
				if err != nil {
					a.err = err
					break
				}
				if !drop && !changed {
					continue
				}
				if cmd.kind == "verify_active" {
					a.err = errors.New("matching active cache remains")
					break
				}
				if drop {
					delete(leasedURL, e.work.URL)
					e.work = Work{}
					e.msg.Message = nil
					e.outputs = nil
					e.saved = false
					e.purged = true
					purgedLeases++
				} else {
					e.work = row.Work
					e.msg = readyMessage(e.work, e.msg)
					e.outputs = cloneReadyOutputs(row.Outputs)
					e.saved = row.Saved
				}
			}
		case "remember_visits", "warm_visits":
			hintStarted := time.Now()
			remember := func() error {
				for _, w := range cmd.puts {
					// A delayed historical hint cannot overwrite a newer pending
					// revisit or its path/provenance improvement eligibility.
					if _, active := c.urls[w.work.URL]; active {
						continue
					}
					if _, leased := leasedURL[w.work.URL]; leased {
						continue
					}
					if c.history != nil && c.history.pendingFingerprint(w.work.URL) {
						continue
					}
					c.Remember(w.work.Site, w.work.URL)
				}
				return nil
			}
			if cmd.kind == "warm_visits" {
				// Advisory commands can outlive their submitter or a purge. Check
				// protection at mutation, without holding a guard while queued.
				refs := make([]string, len(cmd.puts))
				for i := range cmd.puts {
					refs[i] = cmd.puts[i].work.URL
				}
				a.err = o.policy.GuardMany(refs, remember)
			} else {
				a.err = remember()
			}
			if observation := cmd.hintObservation; observation != nil {
				observation.controller.Measure("frontier_history_hint_queue_wait", hintStarted.Sub(observation.queued))
				observation.controller.Measure("frontier_history_hint_apply", time.Since(hintStarted))
				observation.controller.Counter("frontier_history_hint_finished", int64(len(cmd.puts)))
				if a.err != nil {
					observation.controller.Counter("frontier_history_hint_rejected", int64(len(cmd.puts)))
				}
			}
		case "clear_history":
			clear(content[:])
			if c.history != nil {
				c.history.Clear()
			} else {
				c.seen = map[string]map[uint64]struct{}{}
			}
			c.known = 0
			clear(c.scores)
			clear(c.contentHashes)
			clear(c.contentTurn)
			c.rewardSites = nil
			c.rewardTurn = 0
			c.clearClassRewards()
		case "purge_ids":
			if len(cmd.ids) > 128 || len(cmd.rows) > 128 {
				a.err = errors.New("oversized cache cleanup")
				break
			}
			for _, id := range cmd.ids {
				c.Remove(id)
				if e := records[id]; e != nil {
					if e.leased {
						if !e.purged {
							purgedLeases++
						}
						delete(leasedURL, e.work.URL)
						e.work = Work{}
						e.msg.Message = nil
						e.outputs = nil
						e.saved = false
						e.purged = true
					} else {
						delete(records, id)
					}
				}
			}
			for _, row := range cmd.rows {
				w := row.Work
				if e := c.entries[w.ID]; e != nil {
					e.work.Source = w.Source
					e.work.Scope = w.Scope
					e.work.Extra = w.Extra
					e.work.LastError = w.LastError
				}
				if e := records[w.ID]; e != nil && !e.purged {
					e.work.Source = w.Source
					e.work.Scope = w.Scope
					e.work.Extra = w.Extra
					e.work.LastError = w.LastError
					e.msg = readyMessage(e.work, e.msg)
					e.outputs = cloneReadyOutputs(row.Outputs)
					e.saved = row.Saved
				}
			}
		case "invalidate_pending":
			if cacheEpoch == ^uint64(0) {
				a.err = errors.New("ready cache generation exhausted")
				break
			}
			cacheEpoch++
			for id := range c.entries {
				c.Remove(id)
				if record := records[id]; record != nil && !record.leased {
					delete(records, id)
				}
			}

		case "remember_pending":
			if c.history != nil {
				for _, put := range cmd.puts {
					c.history.Pending(put.work)
				}
				c.known = int(c.history.RetainedInsertions())
			}
		case "filter":
			for _, put := range cmd.puts {
				w := put.work
				if _, leased := leasedURL[w.URL]; leased {
					continue
				}
				pendingID, pending := c.urls[w.URL]
				if pending && !put.explicit {
					old := c.entries[pendingID].work
					if !betterPath(w, old) && !betterClass(w, old) {
						continue
					}
				}
				var suppress bool
				if c.history != nil {
					suppress = c.history.Suppresses(w)
					if put.recheckCompleted {
						if hint := c.history.find(URLFingerprint(w.URL)); hint != nil && hint.Flags&historyCompleted != 0 {
							suppress = false
						}
					}
				} else {
					suppress = c.wasSeen(w.Site, w.URL)
				}
				if put.explicit || pending || !suppress {
					// A known pending path/provenance improvement belongs in the active
					// record. New work can remain a compact cold event.
					put.persisted = pending || c.history != nil && c.history.pendingFingerprint(w.URL)
					a.puts = append(a.puts, put)
				}
			}
		case "plan":
			selectedStrategy := strategy
			if strategy == TrapSurvey {
				selectedStrategy = trapSurveyInvestigate
				if cmd.surveyExplore {
					selectedStrategy = trapSurveyExplore
				}
			}
			var rows []Work
			var err error
			if c.classes != nil {
				rows, err = c.PeekClass(selectedStrategy, 1, cmd.availability.Overrides, cmd.class, cmd.availability.DefaultCredit)
			} else {
				rows, err = c.Peek(selectedStrategy, 1, cmd.availability.Overrides, cmd.availability.DefaultCredit)
			}
			a.err = err
			if len(rows) > 0 {
				a.work = &rows[0]
				a.utility = c.scores[rows[0].Site]
			}

		case "restore_event":
			if cmd.checkCacheEpoch && cmd.cacheEpoch != cacheEpoch {
				a.err = errReadyCacheChanged
				break
			}
			if !o.pageMode || len(cmd.rows) == 0 || len(cmd.rows) > 128 {
				a.err = errors.New("invalid event restore")
				break
			}
			var first readyRequestMetadata
			if json.Unmarshal([]byte(cmd.rows[0].Work.Extra), &first) != nil || first.PageSequence < 1 {
				a.err = errors.New("invalid event reference")
				break
			}
			for _, row := range cmd.rows {
				var ref readyRequestMetadata
				if json.Unmarshal([]byte(row.Work.Extra), &ref) != nil || ref.PageSequence != first.PageSequence || ref.PageSlot < 0 || ref.PageSlot >= 128 {
					a.err = errors.New("mixed event restore")
					break
				}
				if row.Work.ID != (uint64(1)<<63)|(uint64(ref.PageSequence)<<7)|uint64(ref.PageSlot) {
					a.err = errors.New("event work identity changed")
					break
				}
				if _, done := completedPageIDs[row.Work.ID]; done {
					continue
				}

				one := applyPut(readyCommand{kind: "restore_event", work: row.Work, persisted: true})
				a.added += one.added
				if one.err != nil {
					a.err = one.err
					break
				}
				if row.Saved && c.entries[row.Work.ID] != nil {
					records[row.Work.ID] = &readyRecord{work: row.Work, msg: readyMessage(row.Work, types.Message{}), outputs: cloneReadyOutputs(row.Outputs), saved: true}
				}
			}

		case "restore_page":
			if o.store == nil || len(cmd.rows) > 128 {
				a.err = errors.New("invalid resident page")
				break
			}
			if len(cmd.rows) == 0 {
				break
			}
			ids := make([]uint64, len(cmd.rows))
			for i, row := range cmd.rows {
				ids[i] = row.Work.ID
			}
			valid, err := o.store.pendingMessageIDs(cmd.context, ids)
			if err != nil {
				a.err = err
				break
			}
			for _, row := range cmd.rows {
				if id, ok := valid[row.Work.ID]; !ok || id != row.Work.MessageID {
					continue
				}
				one := applyPut(readyCommand{kind: "put", work: row.Work, persisted: true})
				a.added += one.added
				if one.err != nil {
					a.err = one.err
					break
				}
				if row.Saved && c.entries[row.Work.ID] != nil {
					records[row.Work.ID] = &readyRecord{work: row.Work, msg: readyMessage(row.Work, types.Message{}), outputs: cloneReadyOutputs(row.Outputs), saved: true}
				}
			}
		case "restore":
			a = applyPut(cmd)
			if a.err == nil && cmd.saved {
				if _, ok := c.entries[cmd.work.ID]; ok {
					records[cmd.work.ID] = &readyRecord{work: cmd.work, msg: readyMessage(cmd.work, types.Message{}), outputs: cloneReadyOutputs(cmd.outputs), saved: true}
				}
			}
		case "put":
			a = applyPut(cmd)
		case "puts":
			if len(cmd.puts) > 128 {
				a.err = errors.New("oversized discovery command")
				break
			}
			for _, put := range cmd.puts {
				one := applyPut(put)
				a.added += one.added
				if one.err != nil {
					a.err = one.err
					break
				}
			}
		case "claim":
			entry := c.entries[cmd.work.ID]
			if entry == nil || entry.work != cmd.work {
				break
			}
			c.Advance(strategy, cmd.work)
			w, _ := c.Remove(cmd.work.ID)
			e := records[w.ID]
			if e == nil {
				e = &readyRecord{work: w, msg: readyMessage(w, types.Message{})}
				records[w.ID] = e
			}
			e.leased = true
			e.msg.DeliveryID = string(types.NewV4())
			leases[e.msg.DeliveryID] = w.ID
			e.release = cmd.release
			leasedURL[w.URL] = w.ID
			a.msg = cloneReadyMessage(e.msg)
		case "end", "discard", "unclaim", "save", "load", "identify", "begin_end", "abort_end":
			id, ok := leases[cmd.msg.DeliveryID]
			e := records[id]
			if !ok || e == nil || !e.leased || e.msg.ID != cmd.msg.ID || e.msg.DeliveryID != cmd.msg.DeliveryID || cmd.msg.DeliveryID == "" {
				a.err = errors.New("stale ready-queue delivery")
				break
			}
			if e.purged && (cmd.kind == "save" || cmd.kind == "load" || cmd.kind == "identify") {
				a.err = protection.ErrBlocked
				break
			}
			switch cmd.kind {
			case "identify":
				copy := e.work
				a.work = &copy
			case "begin_end":
				if e.finishing {
					a.err = errors.New("delivery completion already pending")
					break
				}
				e.finishing = true
				copy := e.work
				a.work = &copy
			case "abort_end":
				e.finishing = false
			case "save":
				if !e.saved {
					for _, out := range cmd.outputs {
						var response message.FetcherResponse
						if json.Unmarshal(out.Message, &response) == nil {
							html := false
							metricHTML := false
							for key, values := range response.Header {
								if strings.EqualFold(key, "Content-Type") && len(values) > 0 && strings.Contains(strings.ToLower(values[0]), "html") {
									html = true
									metricHTML = strings.Contains(strings.ToLower(values[0]), "text/html")
								}
							}
							c.ObserveContent(e.work.Site, response.ContentMD5, response.Success && html)
							if response.Success && response.HTTPCode >= 200 && response.HTTPCode < 300 && metricHTML {
								content.add(response.ContentMD5)
							}
						}
					}
				}
				e.outputs = cloneReadyOutputs(cmd.outputs)
				e.saved = true
			case "load":
				a.outputs = cloneReadyOutputs(e.outputs)
				a.saved = e.saved
			case "unclaim":
				e.leased = false
				delete(leases, cmd.msg.DeliveryID)
				delete(leasedURL, e.work.URL)
				a.releases = []func(){e.release}
				e.release = nil
				if e.purged {
					purgedLeases--
					delete(records, id)
				} else {
					_, a.err = c.Add(e.work)
				}
			case "end", "discard":
				e.leased = false
				if e.purged {
					purgedLeases--
				}
				delete(leases, cmd.msg.DeliveryID)
				e.finishing = false
				delete(leasedURL, e.work.URL)
				a.releases = []func(){e.release}
				e.release = nil
				if cmd.success || cmd.kind == "discard" || e.purged {
					if cmd.kind != "discard" && !e.purged {
						c.Remember(e.work.Site, e.work.URL)
					}
					delete(records, id)
					rememberPageCompletion(id)
					completed++
				} else {
					e.msg.Attempts++
					e.msg.LastError = o.policy.FailureCause(cmd.msg.LastError)
					e.work.LastError = e.msg.LastError
					e.work.QueueAttempts = e.msg.Attempts
					if e.msg.Attempts >= maxAttempts {
						delete(records, id)
						rememberPageCompletion(id)
						failed++
					} else {
						_, a.err = c.Add(e.work)
					}
				}
			}
		case "drop":
			if e := c.entries[cmd.work.ID]; e != nil && e.work.URL == cmd.work.URL {
				c.Remove(cmd.work.ID)
				delete(records, cmd.work.ID)
			}

		case "survey_priority":
			shape, e := trap.Shape(cmd.work.URL)
			if e != nil {
				a.err = e
				break
			}
			for _, id := range c.originIDs(cmd.work.Origin) {
				entry := c.entries[id]
				if entry == nil {
					continue
				}
				p, e := trap.Shape(entry.work.URL)
				if e == nil && p.Pattern == shape.Pattern {
					if e = c.SetSurveyClassification(id, cmd.work.SurveyPriority, cmd.work.SurveyFamily); e != nil {
						a.err = e
						break
					}
					if record := records[id]; record != nil {
						record.work.SurveyPriority = cmd.work.SurveyPriority
						record.work.SurveyFamily = cmd.work.SurveyFamily
					}
				}
			}
		case "cool_pattern":
			pattern := cmd.pattern
			if pattern == "" {
				shape, err := trap.Shape(cmd.work.URL)
				if err != nil {
					a.err = err
					break
				}
				pattern = shape.Pattern
			}
			for _, id := range c.originIDs(cmd.work.Origin) {
				e := c.entries[id]
				if e == nil {
					continue
				}
				p, err := trap.Shape(e.work.URL)
				if err == nil && p.Pattern == pattern {
					c.Remove(id)
					delete(records, id)
				}
			}
			cacheEpoch++
		case "cool_origin":
			for _, id := range c.originIDs(cmd.work.Origin) {
				c.Remove(id)
				delete(records, id)
			}
		case "need_origins":
			for _, origin := range cmd.origins {
				if c.originPending(origin) < cmd.desired {
					a.origins = append(a.origins, origin)
				}
			}

		case "room":
			a.cacheEpoch = cacheEpoch
			a.added = limit - c.Len() - len(leases)
			a.counts = map[string]int64{"evictable": int64(c.Len())}
			if c.classes != nil {
				a.counts["normal_pending"] = int64(c.classes[0].Len())
				a.counts["repeated_pending"] = int64(c.classes[1].Len())
				a.counts["retry_pending"] = int64(c.classes[2].Len())
			}
		case "stats":
			a.contentSketch = append([]byte(nil), content[:]...)
			a.counts = map[string]int64{"pending": int64(c.Len()), "leased": int64(len(leases)), "purged_leases": purgedLeases, "completed": completed, "failed": failed, "pending_and_active": int64(c.Len() + len(leases)), "known_url_fingerprints": int64(c.known)}
			if c.history != nil {
				a.counts["history_filter_bytes"] = int64(c.history.Bytes())
				a.counts["history_filter_generations"] = int64(c.history.generation)
				a.counts["fingerprint_cache_evictions"] = int64(c.history.evictions)
			}
		case "stop":
			for _, e := range records {
				if e.release != nil {
					a.releases = append(a.releases, e.release)
				}
			}
			cmd.reply <- a
			return
		default:
			a.err = errors.New("unknown ready-queue command")
		}
		switch cmd.kind {
		case "invalidate_pending", "restore_event", "put", "puts", "restore", "restore_page", "cool_origin", "claim", "end", "discard", "unclaim", "drop", "save", "purge_ids", "purge_active", "clear_history":
			publish()
		}
		cmd.reply <- a
	}
}

func (q *ReadyQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
func (q *ReadyQueue) Start() error {
	if q.stopping.Load() {
		return ErrClosed
	}
	q.started.Store(true)
	q.signal()
	return nil
}
func (q *ReadyQueue) Prepare() error                 { return nil }
func (q *ReadyQueue) GetChannel() chan types.Message { return q.channel }
func (q *ReadyQueue) Stop() error {
	if !q.stopping.CompareAndSwap(false, true) {
		<-q.closed
		return nil
	}
	close(q.stop)
	<-q.done
	<-q.refillDone
	for _, o := range q.owners {
		r := o.call(context.Background(), readyCommand{kind: "stop"})
		for _, release := range r.releases {
			if release != nil {
				release()
			}
		}
	}
	if a := q.account.Load(); a != nil {
		a.Close()
	}
	var err error
	if q.options.CloseStores {
		for _, store := range q.options.Stores {
			err = errors.Join(err, store.Close())
		}
	}
	close(q.closed)
	return err
}
func (q *ReadyQueue) Close() error { return q.Stop() }
func (q *ReadyQueue) SetDispatchGate(g func(context.Context) (func(), error)) {
	q.gate.Store(&readyGate{g})
}
func (q *ReadyQueue) SetOriginAdmission(c *flow.Controller, local, window, hard int) {
	q.localHostLimit.Store(int64(local))
	a := c.OriginAccount(q.options.Key, local)
	a.SetHardLimit(hard)
	a.SetPaused(q.paused.Load())
	q.account.Store(a)
	q.controller.Store(c)
}
func (q *ReadyQueue) PauseDispatch(paused bool) {
	q.paused.Store(paused)
	if paused {
		if waiting := q.waiting.Load(); waiting != nil {
			waiting.cancel()
		}
	}
	if paused {
		q.ready.Store(0)
	}
	if a := q.account.Load(); a != nil {
		a.SetPaused(paused)
	}
	q.signal()
}
func (q *ReadyQueue) DispatchActive() int { counts, _ := q.Counts(); return int(counts["leased"]) }
func (q *ReadyQueue) SetProtection(p *protection.Policy) {
	if p != q.options.Policy {
		panic("ready queue policy changed")
	}
}
func (q *ReadyQueue) ProtectionPolicy() *protection.Policy { return q.options.Policy }
func (q *ReadyQueue) ExcludedExtensions() []string         { return q.options.Extensions }
func (q *ReadyQueue) FrontierResource()                    {}

func (q *ReadyQueue) ownerIndex(site string) int {
	if q.options.Layout != nil {
		return q.options.Layout.Owner(site)
	}
	return readyBucket(site, len(q.owners))
}
func readyBucket(site string, n int) int {
	var hash uint64 = 14695981039346656037
	for i := 0; i < len(site); i++ {
		hash ^= uint64(site[i])
		hash *= 1099511628211
	}
	return int(hash&4095) % n
}
func (q *ReadyQueue) Discover(ctx context.Context, requests []message.FetcherRequest, explicit bool) (int, error) {
	return q.discover(ctx, requests, explicit, nil)
}
func (q *ReadyQueue) discover(ctx context.Context, requests []message.FetcherRequest, explicit bool, originals []types.Message) (int, error) {
	added := 0
	groups := make([][]readyCommand, len(q.owners))
	locations := []string{}
	count := 0
	flush := func() error {
		if count == 0 {
			return nil
		}
		applyGroup := func(i int, group []readyCommand) (int, error) {
			if len(q.options.Stores) != 0 {
				filtered := q.owners[i].call(ctx, readyCommand{kind: "filter", puts: group})
				if filtered.err != nil {
					return 0, filtered.err
				}
				group = filtered.puts
				if len(group) == 0 {
					return 0, nil
				}
				if q.options.ColdEvents && !explicit {
					staged := make([]readyCommand, 0, len(group))
					active := make([]readyCommand, 0, len(group))
					for _, put := range group {
						if put.persisted {
							active = append(active, put)
						} else {
							staged = append(staged, put)
						}
					}
					if len(staged) > 0 {
						works := make([]Work, len(staged))
						refs := []string{}
						for n, put := range staged {
							works[n] = put.work
							works[n].MessageID = put.msg.ID
							refs = append(refs, put.work.URL, put.work.Source, put.work.Scope)
							refs = append(refs, nativeMetadataURLs(put.work.Extra)...)
						}
						_, err := q.options.Stores[i].Stage(ctx, works)
						if err != nil {
							if errors.Is(err, protection.ErrBlocked) {
								err = protection.ErrChanged
							}
							return 0, err
						}
						err = q.options.Policy.GuardMany(refs, func() error { return q.owners[i].call(ctx, readyCommand{kind: "remember_pending", puts: staged}).err })
						if err != nil {
							if errors.Is(err, protection.ErrBlocked) {
								err = protection.ErrChanged
							}
							return 0, err
						}
					}
					group = active
					if len(group) == 0 {
						return len(staged), nil
					}
				}

				works := make([]Work, len(group))
				for n, command := range group {
					works[n] = command.work
					works[n].MessageID = command.msg.ID
				}
				stored, err := q.options.Stores[i].Offer(ctx, works)
				if err != nil {
					if errors.Is(err, protection.ErrBlocked) {
						return 0, protection.ErrChanged
					}
					return 0, err
				}
				for n, work := range stored {
					group[n].work, group[n].persisted = work, true
				}
			}
			groupAdded := 0
			cachePut := func() error {
				answer := q.owners[i].call(ctx, readyCommand{kind: "puts", puts: group})
				groupAdded = answer.added
				return answer.err
			}
			if len(q.options.Stores) != 0 {
				refs := []string{}
				for _, command := range group {
					refs = append(refs, command.work.URL, command.work.Source, command.work.Scope)
					refs = append(refs, nativeMetadataURLs(command.work.Extra)...)
				}
				err := q.options.Policy.GuardMany(refs, cachePut)
				if errors.Is(err, protection.ErrBlocked) {
					err = protection.ErrChanged
				}
				return groupAdded, err
			}
			return groupAdded, cachePut()
		}
		apply := func() error {
			type result struct {
				added int
				err   error
			}
			results := make(chan result, len(groups))
			started := 0
			for i, group := range groups {
				if len(group) == 0 {
					continue
				}
				started++
				go func(i int, group []readyCommand) { n, e := applyGroup(i, group); results <- result{n, e} }(i, group)
			}
			var failed error
			// Wait for EVERY accepted shard mutation, including cancellation and
			// partial failures. No late cache writer may outlive its policy fence.
			for n := 0; n < started; n++ {
				r := <-results
				added += r.added
				failed = errors.Join(failed, r.err)
			}
			return failed
		}

		var err error
		if len(q.options.Stores) != 0 {
			err = apply()
		} else {
			err = q.options.Policy.GuardMany(locations, apply)
		}
		groups = make([][]readyCommand, len(q.owners))
		locations = nil
		count = 0
		q.signal()
		// A blocked child discovery does not mean its parent page is blocked.
		// Retry the parent under current policy instead of acknowledging and
		// discarding unrelated children (including partial shard failures).
		if errors.Is(err, protection.ErrBlocked) {
			return protection.ErrChanged
		}
		return err
	}
	for index, r := range requests {
		if len(nativeMetadataURLs(string(r.RequestID), string(r.FrontierGeneration))) > 0 {
			return added, errors.New("request identities must not contain destinations")
		}
		u, err := url.Parse(r.URI)
		if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return added, errors.New("invalid ready-queue URL")
		}
		u.Host = strings.ToLower(u.Host)
		u.Fragment = ""
		if u.Path == "" {
			u.Path = "/"
		}
		uri := u.String()
		if !util.URLHostnameAllowed(uri, q.options.AllowedHostSuffixes) || util.URLFileExcluded(uri, q.options.Extensions) {
			continue
		}
		if err = q.options.Policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return added, err
		}
		w := Work{URL: uri, Origin: u.Scheme + "://" + u.Host, Site: site.Key(uri), Source: r.Origin, Scope: r.ScopeRoot, Depth: r.Depth, Hops: r.Hops}
		w.RequestID = string(r.RequestID)
		w.QueuedAt = r.QueuedAt
		if r.Attempt != 0 || r.FrontierGeneration != "" {
			extra, e := json.Marshal(readyRequestMetadata{Attempt: r.Attempt, Generation: r.FrontierGeneration})
			if e != nil {
				return added, e
			}
			clean, e := q.options.Policy.SanitizePayload(extra)
			if e != nil {
				return added, e
			}
			w.Extra = string(clean)
		}

		for _, ref := range []*string{&w.Source, &w.Scope} {
			if *ref != "" {
				if err = q.options.Policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
					*ref = ""
				} else if err != nil {
					return added, err
				}
			}
		}
		var original types.Message
		if index < len(originals) {
			original = originals[index]
			if len(nativeMetadataURLs(original.ID)) > 0 {
				return added, errors.New("delivery identities must not contain destinations")
			}
			w.QueueAttempts = original.Attempts
			if original.LastError != "" {
				w.LastError = q.options.Policy.FailureCause(original.LastError)
			}
		}
		bucket := q.ownerIndex(w.Site)
		groups[bucket] = append(groups[bucket], readyCommand{work: w, explicit: explicit, msg: original})
		locations = append(locations, uri)
		if w.Source != "" {
			locations = append(locations, w.Source)
		}
		if w.Scope != "" {
			locations = append(locations, w.Scope)
		}
		count++
		if count == 128 {
			if err := flush(); err != nil {
				return added, err
			}
		}

	}
	if err := flush(); err != nil {
		return added, err
	}
	return added, nil
}
func (q *ReadyQueue) Put(m types.Message, priority int) error {
	return q.PutContext(context.Background(), m, priority)
}
func (q *ReadyQueue) PutContext(ctx context.Context, m types.Message, priority int) error {
	var r message.FetcherRequest
	if err := json.Unmarshal(m.Message, &r); err != nil {
		return err
	}
	_, err := q.discover(ctx, []message.FetcherRequest{r}, r.Origin == "", []types.Message{m})
	return err
}
func (q *ReadyQueue) Counts() (map[string]int64, error) {
	all := map[string]int64{}
	var content contentCardinality
	if q.stopping.Load() {
		return all, ErrClosed
	}
	for _, o := range q.owners {
		r := o.call(context.Background(), readyCommand{kind: "stats"})
		if r.err != nil {
			return nil, r.err
		}
		content.merge(r.contentSketch)
		for k, v := range r.counts {
			all[k] += v
		}
	}
	if len(q.options.Stores) != 0 {
		all["resident_pending"] = all["pending"]
		var pending, failed, completed, staged int64
		for _, store := range q.options.Stores {
			p, f, c, n, err := store.nativeCounters(context.Background())
			if err != nil {
				return nil, err
			}
			staged += n
			pending += p
			failed += f
			completed += c
		}
		all["pending"] = max(int64(0), pending-(all["leased"]-all["purged_leases"]))
		all["pending_and_active"] = all["pending"] + all["leased"]
		all["staged"] = staged
		all["failed"] = failed
		all["completed"] = completed
	}
	all["unique_html"] = content.estimate()
	all["unique_html_estimated"] = 1
	all["unique_html_error_ppm"] = 8125
	all["terminal_outcomes"] = all["completed"] + all["failed"]
	return all, nil
}
func (q *ReadyQueue) Len() int64 {
	c, e := q.Counts()
	if e != nil {
		return -1
	}
	return c["pending"] + c["leased"]
}
func (q *ReadyQueue) Performance() map[string]int64 {
	if a := q.account.Load(); a != nil {
		metrics := a.Metrics()
		metrics["admission_ready"] = q.ready.Load()
		return metrics
	}
	return map[string]int64{}
}
func (q *ReadyQueue) delivery(m types.Message, kind string, success bool, outputs []types.Message) readyAnswer {
	var r message.FetcherRequest
	if err := json.Unmarshal(m.Message, &r); err != nil {
		return readyAnswer{err: err}
	}
	return q.owners[q.ownerIndex(site.Key(r.URI))].call(context.Background(), readyCommand{kind: kind, work: Work{URL: r.URI}, msg: m, success: success, outputs: outputs})
}
func (q *ReadyQueue) EndTransaction(m types.Message, success bool) error {
	if len(q.options.Stores) != 0 {
		active := q.delivery(m, "begin_end", success, nil)
		if active.err != nil {
			return active.err
		}
		w := *active.work
		store := q.options.Stores[q.ownerIndex(w.Site)]
		if err := store.Finish(context.Background(), w.ID, m.ID, success, m.LastError, q.options.MaxAttempts); err != nil {
			q.delivery(m, "abort_end", false, nil)
			return err
		}
	}
	var r readyAnswer
	err := q.options.Policy.GuardMany(protection.PayloadURLs(m.Message), func() error { r = q.delivery(m, "end", success, nil); return r.err })
	if errors.Is(err, protection.ErrBlocked) {
		r = q.delivery(m, "discard", true, nil)
		err = r.err
	}
	if err != nil {
		return err
	}
	for _, release := range r.releases {
		if release != nil {
			release()
		}
	}
	q.signal()
	return r.err
}
func (q *ReadyQueue) LoadOutputs(m types.Message) ([]types.Message, bool, error) {
	r := q.delivery(m, "load", false, nil)
	return r.outputs, r.saved, r.err
}
func (q *ReadyQueue) SaveOutputs(m types.Message, outputs []types.Message) error {
	clean := make([]types.Message, 0, len(outputs))
	for _, out := range outputs {
		if out.MessageType != types.FetcherResponseType {
			return errors.New("RAM ready queue supports fetch-response outputs only")
		}
		var response message.FetcherResponse
		if err := json.Unmarshal(out.Message, &response); err != nil {
			return err
		}
		raw, err := json.Marshal(response)
		if err != nil {
			return err
		}
		raw, err = q.options.Policy.SanitizePayload(raw)
		if err != nil {
			return err
		}
		if raw != nil {
			out.Message = raw
			clean = append(clean, out)
		}
	}
	if len(q.options.Stores) != 0 {
		active := q.delivery(m, "identify", false, nil)
		if active.err != nil {
			return active.err
		}
		w := *active.work
		until, err := q.options.Stores[q.ownerIndex(w.Site)].saveOutcome(context.Background(), w.ID, m.ID, clean, q.options.Backoff)
		if err != nil {
			return err
		}
		if until > time.Now().UnixNano() {
			if answer := q.owners[q.ownerIndex(w.Site)].call(context.Background(), readyCommand{kind: "cool_origin", work: w}); answer.err != nil {
				return answer.err
			}
		}

		locations := protection.PayloadURLs(m.Message)
		for _, out := range clean {
			locations = append(locations, protection.PayloadURLs(out.Message)...)
		}
		return q.options.Policy.GuardMany(locations, func() error { return q.delivery(m, "save", false, clean).err })
	}
	return q.options.Policy.GuardPayload(m.Message, func() error { return q.delivery(m, "save", false, clean).err })
}

func (q *ReadyQueue) deliver() {
	defer close(q.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-q.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	lastSite := ""
	step := uint64(0)
	normalStep := uint64(0)
	retryCredit := float64(0)
	for {
		var changes <-chan struct{}
		if a := q.account.Load(); a != nil {
			changes = a.Changes()
		}
		select {
		case <-q.stop:
			return
		case <-tick.C:
		case <-q.wake:
		case <-changes:
		}
		if !q.started.Load() || q.paused.Load() {
			continue
		}
		q.ready.Store(0)
		availability := Availability{DefaultCredit: 1, Overrides: map[string]int{}}
		passStarted := time.Now()
		capacityWait := time.Duration(0)
		delivered := false
		selectionRecorded := false
		forceSurveyExplore := false
		for tries := 0; tries < 128; tries++ {
			begin := time.Now()
			type head struct {
				node    int
				work    Work
				utility float64
			}
			gather := func(class int) []head {
				heads := []head{}
				// Independent partitions compute heads together. Do not turn a
				// sharded read into N serial owner round trips.
				replies := make([]<-chan readyAnswer, len(q.owners))
				for i, o := range q.owners {
					cached := false
					if page := o.heads.Load(); page != nil && q.options.Strategy != TrapSurvey {
						candidates := page.heads
						if class >= 0 {
							candidates = page.classes[class]
						}
						for _, candidate := range candidates {
							credit, found := availability.Overrides[candidate.work.Origin]
							if !found {
								credit = availability.DefaultCredit
							}
							if credit > 0 {
								heads = append(heads, head{i, candidate.work, candidate.utility})
								cached = true
								break
							}
						}
						// A full page is only a bounded window. If it is unavailable,
						// ask the authoritative owner about ready origins beyond it.
						if !cached && len(candidates) < 32 {
							cached = true
						}
					}
					if !cached {
						replies[i], _ = o.submit(ctx, readyCommand{kind: "plan", availability: availability, class: class, surveyExplore: q.options.Strategy == TrapSurvey && (forceSurveyExplore || !trapSurveyTurn(step, q.options.Traps.Survey.Effective().ExplorationPercent))})
					}
				}
				for i, reply := range replies {
					if reply == nil {
						continue
					}
					var r readyAnswer
					select {
					case r = <-reply:
					case <-ctx.Done():
						return nil
					}
					if r.work != nil {
						heads = append(heads, head{i, *r.work, r.utility})
					}
				}
				return heads
			}
			normalHeads := func() []head {
				if settings := q.options.RepeatedPages; settings != nil && settings.Mode == "deprioritize" {
					class := 0
					if repetition.Turn(normalStep, settings.AdmissionShare) {
						class = 1
					}
					heads := gather(class)
					if len(heads) == 0 {
						heads = gather(1 - class)
					}
					return heads
				}
				if q.options.Retry != nil {
					return append(gather(0), gather(1)...)
				}
				return gather(-1)
			}
			var heads []head
			if q.options.Retry != nil && retryCredit+q.options.Retry.Share >= 1 {
				heads = gather(2)
				if len(heads) == 0 {
					heads = normalHeads()
				}
			} else {
				heads = normalHeads()
				if len(heads) == 0 && q.options.Retry != nil {
					heads = gather(2)
				}
			}
			if ctx.Err() != nil {
				return
			}
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_queue_plan", time.Since(begin))
			}
			if len(heads) == 0 {
				break
			}
			sort.Slice(heads, func(i, j int) bool {
				a, b := heads[i], heads[j]
				switch q.options.Strategy {
				case BreadthFirst:
					if a.work.Depth != b.work.Depth {
						return a.work.Depth < b.work.Depth
					}
				case DepthFirst:
					if a.work.Depth != b.work.Depth {
						return a.work.Depth > b.work.Depth
					}
				case Adaptive:
					if step%5 != 4 && a.utility != b.utility {
						return a.utility > b.utility
					}
				}
				ar, br := a.work.Site > lastSite, b.work.Site > lastSite
				if ar != br {
					return ar
				}
				return a.work.Site < b.work.Site
			})
			chosen := heads[0]
			w := chosen.work
			if err := q.options.Policy.Check(w.URL); err != nil {
				if errors.Is(err, protection.ErrBlocked) {
					if errors.Is(q.options.Policy.CheckOrigin(w.Origin), protection.ErrBlocked) {
						availability.Overrides[w.Origin] = 0
					}
					q.owners[chosen.node].call(ctx, readyCommand{kind: "drop", work: w})
					continue
				}
				break
			}
			if check := q.urlEligibility.Load(); check != nil {
				excluded, err := check.check(ctx, w.URL)
				if err != nil {
					break
				}
				if excluded {
					kind := "cool_origin"
					if q.options.Traps != nil && q.options.Traps.Expanded.Enabled {
						kind = "cool_pattern"
					} else {
						availability.Overrides[w.Origin] = 0
					}
					q.owners[chosen.node].call(ctx, readyCommand{kind: kind, work: w})
					continue
				}
			}
			if admission := q.originAdmission.Load(); admission != nil {
				allowed, err := admission.ready(w)
				if err != nil {
					q.failure.Store(&readyFailure{err})
					break
				}
				if !allowed {
					availability.Overrides[w.Origin] = 0
					q.owners[chosen.node].call(ctx, readyCommand{kind: "cool_origin", work: w})
					continue
				}
			}
			if survey := q.surveyAdmission.Load(); survey != nil {
				allowed, err := survey.admit(ctx, w)
				if err != nil {
					q.failure.Store(&readyFailure{err: err})
					break
				}
				if !allowed {
					forceSurveyExplore = true
					q.owners[chosen.node].call(ctx, readyCommand{kind: "cool_pattern", work: w})
					continue
				}
			}
			publication, host, execution := func() {}, func() {}, func() {}
			if a := q.account.Load(); a != nil {
				id := q.options.Key + "\x00" + strconv.Itoa(chosen.node) + ":" + strconv.FormatUint(w.ID, 10)
				var ok bool
				publication, ok = a.TakePublication(id, w.Origin)
				if !ok {
					availability.Overrides[w.Origin] = 0
					continue
				}
				host, ok = a.TryLease(id, w.Origin)
				if !ok {
					publication()
					availability.Overrides[w.Origin] = 0
					continue
				}
			}
			if g := q.gate.Load(); g != nil {
				q.ready.Store(1) // observed host-admissible demand, not the stored URL count
				attempt, stop := context.WithCancel(ctx)
				waiting := &readyWait{cancel: stop}
				q.waiting.Store(waiting)
				if q.paused.Load() {
					stop()
				}
				waitStarted := time.Now()
				release, err := g.acquire(attempt)
				waitElapsed := time.Since(waitStarted)
				capacityWait += waitElapsed
				if c := q.controller.Load(); c != nil {
					c.Measure("frontier_queue_capacity_wait", waitElapsed)
				}
				q.waiting.CompareAndSwap(waiting, nil)
				stop()
				if err != nil {
					host()
					publication()
					break
				}
				execution = release
			}
			release := func() { host(); publication(); execution() }
			if q.paused.Load() {
				release()
				break
			}
			if err := q.options.Policy.Check(w.URL); err != nil {
				release()
				if errors.Is(err, protection.ErrBlocked) {
					if errors.Is(q.options.Policy.CheckOrigin(w.Origin), protection.ErrBlocked) {
						availability.Overrides[w.Origin] = 0
					}
					q.owners[chosen.node].call(ctx, readyCommand{kind: "drop", work: w})
					continue
				}
				break
			}
			if check := q.urlEligibility.Load(); check != nil {
				excluded, err := check.check(ctx, w.URL)
				if err != nil {
					release()
					break
				}
				if excluded {
					release()
					availability.Overrides[w.Origin] = 0
					q.owners[chosen.node].call(ctx, readyCommand{kind: "cool_origin", work: w})
					continue
				}
			}
			if admission := q.originAdmission.Load(); admission != nil {
				allowed, err := admission.claim(ctx, w)
				if err != nil || !allowed {
					release()
					q.ready.Store(0)
					if err != nil {
						q.failure.Store(&readyFailure{err})
						break
					}
					availability.Overrides[w.Origin] = 0
					q.owners[chosen.node].call(ctx, readyCommand{kind: "cool_origin", work: w})
					continue
				}
			}
			if admission := q.dispatchAdmission.Load(); admission != nil {
				allowed, err := admission.claim(ctx, w)
				if err != nil || !allowed {
					release()
					if err != nil {
						q.failure.Store(&readyFailure{err})
					}
					break
				}
			}
			sendContext, cancelSend := context.WithCancel(ctx)
			pendingSend := &readyWait{cancel: cancelSend}
			q.waiting.Store(pendingSend)
			if q.paused.Load() {
				cancelSend()
			}
			r := q.owners[chosen.node].call(ctx, readyCommand{kind: "claim", work: w, release: release})
			if r.err != nil || r.msg.ID == "" {
				q.waiting.CompareAndSwap(pendingSend, nil)
				cancelSend()
				release()
				continue
			}
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_queue_selection", time.Since(passStarted)-capacityWait)
				selectionRecorded = true
			}
			select {
			case q.channel <- r.msg:
				lastSite = w.Site
				if policy := q.options.Retry; policy != nil {
					retryCredit += policy.Share
					if retryCredit >= 1 {
						retryCredit -= 1
					}
				}
				if !w.Retry {
					normalStep++
				}
				step++
				delivered = true
				if c := q.controller.Load(); c != nil {
					c.Counter("frontier_queue_deliveries", 1)
					c.Measure("frontier_queue_delivery", time.Since(passStarted))
				}
				q.signal()
			case <-sendContext.Done():
				reverted := q.delivery(r.msg, "unclaim", false, nil)
				for _, release := range reverted.releases {
					if release != nil {
						release()
					}
				}
			case <-q.stop:
				q.waiting.CompareAndSwap(pendingSend, nil)
				cancelSend()
				return
			}
			q.waiting.CompareAndSwap(pendingSend, nil)
			cancelSend()
			break
		}
		if !delivered && !selectionRecorded {
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_queue_selection", time.Since(passStarted)-capacityWait)
			}
		}
	}
}
