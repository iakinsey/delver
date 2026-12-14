package originfrontier

// PagedQueue is the resident origin frontier's worker queue. Cold discoveries remain
// durable pages. Shard owners schedule bounded resident heads; acknowledging a
// delivery updates its page bitmap, never an indexed per-URL request row.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type PagedQueue struct {
	auditBusy                    atomic.Bool
	dispatches                   atomic.Int64
	lifecycleNextCleanup         atomic.Int64
	lifecycleCleanupRemaining    atomic.Int64
	lifecycleCleanupEmpty        atomic.Uint32
	lifecycleExpiryTurn          [8]atomic.Uint64
	lifecyclePending             [8]atomic.Bool
	lifecycleRevisitAfter        [8]atomic.Pointer[string]
	lifecycleRevisitTurn         [8]atomic.Uint64
	lifecycleTurn                atomic.Uint64
	completionMaintenanceTurn    atomic.Uint64
	completionMaintenanceAfter   [8]atomic.Pointer[string]
	completionMaintenancePending [8]atomic.Bool
	lifecycleUnavailable         atomic.Int64
	stoppedCounts                atomic.Pointer[stoppedPageCounts]
	routingContinuations         [8]atomic.Pointer[routingContinuation]
	routingStarted               time.Time
	routingDedicated             atomic.Bool
	routingWake                  chan struct{}
	backends                     []pageBackend
	*ReadyQueue
	pages                                                                                    []pageBackend
	pageStop, pageDone, pageClosed                                                           chan struct{}
	pageClosing                                                                              atomic.Bool
	reportReceiver                                                                           atomic.Pointer[report.Store]
	nativeURLAccounting                                                                      atomic.Bool
	nativeHTTPWriter                                                                         atomic.Pointer[nativeHTTPReporter]
	trapTurn                                                                                 atomic.Uint64
	trapAfter                                                                                [8]atomic.Pointer[string]
	repeatedTurn                                                                             atomic.Uint64
	repeatedCompleted                                                                        atomic.Uint64
	repeatedWaitSource                                                                       atomic.Uint64
	repeatedLookupReuses                                                                     atomic.Uint64
	repeatedAfter                                                                            [8]atomic.Pointer[string]
	reportTurn                                                                               atomic.Uint64
	checkpointPasses                                                                         atomic.Int64
	checkpointBusy                                                                           atomic.Int64
	checkpointFrames                                                                         atomic.Int64
	checkpointApplied                                                                        atomic.Int64
	historyLookups                                                                           atomic.Int64
	historyHits                                                                              atomic.Int64
	historyMissing                                                                           atomic.Int64
	cleanupRecords                                                                           [7]atomic.Int64
	cleanupReceiptChecks                                                                     atomic.Int64
	cleanupReceiptSkips                                                                      atomic.Int64
	routingTurn                                                                              atomic.Uint64
	routingOwners                                                                            [8]atomic.Bool
	routingCompleted                                                                         atomic.Uint64
	routingBudgetFallbacks                                                                   atomic.Uint64
	routingFactCandidates, routingFactElisions, routingFactURIProbes, routingFactUnavailable atomic.Int64
	projectionBusy                                                                           atomic.Bool
	reportWake                                                                               chan struct{}
}

type stoppedPageCounts struct {
	counts map[string]int64
	err    error
}

var _ queue.Queue = (*PagedQueue)(nil)
var _ queue.OutputStore = (*PagedQueue)(nil)

var errReadyCacheChanged = errors.New("ready page cache generation changed")

func NewPagedQueue(cores []*Core, pages []*PageEvents, options ReadyQueueOptions) (*PagedQueue, error) {
	backends := make([]pageBackend, len(pages))
	for i, page := range pages {
		if page == nil {
			return nil, errors.New("page store required")
		}
		backends[i] = page
	}
	options.Pages = backends
	q, err := newBackendPagedQueue(cores, backends, options)
	if q != nil {
		q.pages = backends
	}
	return q, err
}
func newBackendPagedQueue(cores []*Core, pages []pageBackend, options ReadyQueueOptions) (*PagedQueue, error) {

	if len(pages) != len(cores) || len(options.Stores) > 0 {
		return nil, errors.New("page owners must match resident shards")
	}
	for _, c := range cores {
		if c.Len() != 0 {
			return nil, errors.New("page owners start with empty resident heads; import pending work as durable pages")
		}
	}
	for _, page := range pages {
		if options.RepeatedPages != nil && options.RepeatedPages.Mode != "off" {
			if _, ok := page.(*SpinePageBackend); !ok {
				return nil, errors.New("repeated-page processing requires native spine evidence ownership")
			}
		}
		if page == nil {
			return nil, errors.New("page store required")
		}
	}
	for _, backend := range pages {
		if native, ok := backend.(*SpinePageBackend); ok {
			enabled := options.Traps != nil && options.Traps.Enabled && options.Traps.Automatic && options.Traps.Expanded.Enabled
			if err := native.Store.setPatternEnforcement(context.Background(), enabled); err != nil {
				return nil, err
			}
			if err := native.Store.setSurveyMode(context.Background(), options.Strategy == TrapSurvey, surveySettingsEpoch(options.Traps)); err != nil {
				return nil, err
			}
		}
	}
	options.PageMode = true
	ram, err := newOriginReadyQueue(cores, options)
	if err != nil {
		return nil, err
	}
	q := &PagedQueue{routingStarted: time.Now(), routingWake: make(chan struct{}, 8), ReadyQueue: ram, backends: pages, pageStop: make(chan struct{}), pageDone: make(chan struct{}), pageClosed: make(chan struct{}), reportWake: make(chan struct{}, 1)}
	if options.Strategy == TrapSurvey {
		ram.surveyAdmission.Store(&readySurveyAdmission{admit: q.surveyAdmission})
	}
	if options.Traps != nil && options.Traps.Enabled {
		for _, backend := range pages {
			if _, ok := backend.(*SpinePageBackend); !ok {
				ram.Stop()
				return nil, errors.New("trap event processing requires native spine ownership")
			}
		}
		ram.urlEligibility.Store(&readyURLEligibility{check: q.TrapURLBlocked})
		if options.Traps.Expanded.Enabled {
			for _, backend := range pages {
				if err := backend.(*SpinePageBackend).Store.enablePatternGroups(context.Background()); err != nil {
					ram.Stop()
					return nil, err
				}
			}
		}
	}
	if options.Retry != nil {
		ram.originAdmission.Store(&readyOriginAdmission{ready: q.nativeOriginReady, claim: q.claimNativeOriginProbe})
	}
	if err := q.prepareDispatchBudget(context.Background()); err != nil {
		ram.Stop()
		return nil, err
	}
	go q.fillPages()
	return q, nil
}
func (q *PagedQueue) Stop() error {
	if !q.pageClosing.CompareAndSwap(false, true) {
		<-q.pageClosed
		return nil
	}
	close(q.pageStop)
	<-q.pageDone
	// Retain only the small reporting sketch before the resident owners stop.
	// Durable totals are read below after all dispatch ownership is released.
	ramCounts, countErr := q.ReadyQueue.Counts()
	err := q.ReadyQueue.Stop()
	if countErr == nil {
		ramCounts["leased"], ramCounts["purged_leases"] = 0, 0
		ramCounts, countErr = q.pageCounts(ramCounts)
	}
	q.stoppedCounts.Store(&stoppedPageCounts{counts: ramCounts, err: countErr})
	for _, page := range q.backends {
		err = errors.Join(err, page.Close())
	}
	if writer := q.nativeHTTPWriter.Load(); writer != nil {
		writer.unbind()
	}
	close(q.pageClosed)
	return err
}
func (q *PagedQueue) Close() error { return q.Stop() }
func (q *PagedQueue) Put(m types.Message, priority int) error {
	return q.PutContext(context.Background(), m, priority)
}
func (q *PagedQueue) PutContext(ctx context.Context, m types.Message, priority int) error {
	var request message.FetcherRequest
	if err := json.Unmarshal(m.Message, &request); err != nil {
		return err
	}
	_, err := q.discoverPages(ctx, []message.FetcherRequest{request}, request.Origin == "", []types.Message{m})
	return err
}

func (q *PagedQueue) Discover(ctx context.Context, requests []message.FetcherRequest, explicit bool) (int, error) {
	return q.discoverPages(ctx, requests, explicit, nil)
}
func (q *PagedQueue) discoverPages(ctx context.Context, requests []message.FetcherRequest, explicit bool, originals []types.Message) (int, error) {
	added := 0
	groups := make([][]readyCommand, len(q.owners))
	count := 0
	flush := func() error {
		type result struct {
			n   int
			err error
		}
		done := make(chan result, len(groups))
		started := 0
		for node, group := range groups {
			if len(group) == 0 {
				continue
			}
			started++
			go func(node int, group []readyCommand) {
				answer := q.filterPageDiscoveries(ctx, node, group)
				if answer.err != nil {
					done <- result{err: answer.err}
					return
				}
				n, err := q.commitPageDiscoveries(ctx, node, answer.puts)
				done <- result{n, err}
			}(node, group)
		}
		var err error
		for i := 0; i < started; i++ {
			r := <-done
			added += r.n
			err = errors.Join(err, r.err)
		}
		groups = make([][]readyCommand, len(q.owners))
		count = 0
		q.signal()
		return err
	}
	for i, request := range requests {
		var original types.Message
		if i < len(originals) {
			original = originals[i]
		}
		put, allowed, err := q.preparePageDiscovery(ctx, request, original)
		if err != nil {
			return added, err
		}
		if !allowed {
			continue
		}
		put.explicit = explicit
		node := q.ownerIndex(put.work.Site)
		groups[node] = append(groups[node], put)
		count++
		if count == 128 {
			if err := flush(); err != nil {
				return added, err
			}
		}
	}

	if count > 0 {
		if err := flush(); err != nil {
			return added, err
		}
	}
	return added, nil
}
func pageWork(event PageEvent, slot int, shardID string) (Work, error) {
	w := event.Work[slot]
	if event.Sequence < 1 || uint64(event.Sequence) > ((uint64(1)<<56)-1) || slot < 0 || slot >= 128 {
		return w, errors.New("page identity range exhausted")
	}
	w.ID = (uint64(1) << 63) | (uint64(event.Sequence) << 7) | uint64(slot)
	if w.MessageID == "" {
		w.MessageID = "page:" + shardID + ":" + strconv.FormatInt(event.Sequence, 10) + ":" + strconv.Itoa(slot)
	}
	if w.RequestID == "" {
		w.RequestID = w.MessageID
	}
	var extra readyRequestMetadata
	if w.Extra != "" {
		if err := json.Unmarshal([]byte(w.Extra), &extra); err != nil {
			return w, err
		}
	}
	extra.PageSequence, extra.PageSlot = event.Sequence, slot
	raw, err := json.Marshal(extra)
	w.Extra = string(raw)
	return w, err
}
func (q *PagedQueue) fillPages() {
	surveyTurns := make([]uint64, len(q.backends))
	defer close(q.pageDone)
	cursors := make([]int64, len(q.backends))
	offsets := make([]int, len(q.backends))
	originReady := make([]bool, len(q.backends))
	originAfter := make([]PageOriginHead, len(q.backends))
	classAfter := make([][priorityClassCount]PageOriginHead, len(q.backends))
	fillTurns := make([]uint64, len(q.backends))
	cacheEpochs := make([]uint64, len(q.backends))
	type position struct {
		complete bool
		sequence int64
		slot     int
	}
	positions := make([]map[string]position, len(q.backends))
	for i := range positions {
		positions[i] = map[string]position{}
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-q.pageStop:
			return
		case <-tick.C:
		}
		if !q.started.Load() || q.paused.Load() {
			continue
		}
		for node, page := range q.backends {
			selectionStrategy := q.options.Strategy
			if selectionStrategy == TrapSurvey {
				if !trapSurveyTurn(surveyTurns[node], q.options.Traps.Survey.Effective().ExplorationPercent) {
					selectionStrategy = trapSurveyExplore
				}
				surveyTurns[node]++
			}
			select {
			case <-q.pageStop:
				return
			default:
			}
			room := q.owners[node].call(context.Background(), readyCommand{kind: "room"})
			if room.err != nil {
				return
			}
			if cacheEpochs[node] != room.cacheEpoch {
				cacheEpochs[node] = room.cacheEpoch
				clear(positions[node])
				classAfter[node] = [priorityClassCount]PageOriginHead{}
				originAfter[node] = PageOriginHead{}
				cursors[node], offsets[node] = 0, 0
			}
			class := -1
			missingClass := false
			classCount := 2
			if q.options.Retry != nil {
				classCount = priorityClassCount
			}
			if settings := q.options.RepeatedPages; q.options.Retry != nil || settings != nil && settings.Mode == "deprioritize" {
				class = int(fillTurns[node] % uint64(classCount))
				fillTurns[node]++
				if native, ok := page.(*SpinePageBackend); ok {
					for candidate, name := range []string{"normal_pending", "repeated_pending", "retry_pending"}[:classCount] {
						if room.counts[name] == 0 {
							heads, e := native.ReadyClassHeads(context.Background(), PageOriginHead{}, 1, selectionStrategy, candidate)
							if e == nil && len(heads) > 0 {
								missingClass = true
							}
						}
					}
				}
			}
			if room.added < min(128, max(1, q.owners[node].limit/4)) && q.ready.Load() > 0 && !missingClass {
				continue
			}
			began := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)

			readAt := time.Now()
			var events []PageEvent
			var err error
			if !originReady[node] {
				originReady[node], err = page.BuildOriginDirectory(ctx)
				if err != nil || !originReady[node] {
					cancel()
					if c := q.controller.Load(); c != nil {
						c.Measure("frontier_queue_refill", time.Since(began))
					}
					if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
						q.failure.Store(&readyFailure{err})
					}
					continue
				}
			}
			err = page.PromoteDueOrigins(ctx, time.Now().UnixNano())
			var heads []PageOriginHead
			var e error
			if err == nil {
				if class >= 0 {
					native, ok := page.(interface {
						ReadyClassHeads(context.Context, PageOriginHead, int, Strategy, int) ([]PageOriginHead, error)
					})
					if !ok {
						e = errors.New("native class head capability required")
					} else {
						for attempt := 0; attempt < classCount; attempt++ {
							heads, e = native.ReadyClassHeads(ctx, classAfter[node][class], 32, selectionStrategy, class)
							if e != nil || len(heads) > 0 {
								break
							}
							classAfter[node][class] = PageOriginHead{}
							class = (class + 1) % classCount
						}
					}
				} else {
					heads, e = page.ReadyOriginHeads(ctx, originAfter[node], 32, selectionStrategy)
				}
			} else {
				e = err
			}
			err = e
			selectedOrigin := ""
			selectedPosition := ""
			if err == nil {
				if len(heads) == 0 {
					if class >= 0 {
						classAfter[node][class] = PageOriginHead{}
					} else {
						originAfter[node] = PageOriginHead{}
					}
				}
				for _, head := range heads {
					if class >= 0 {
						classAfter[node][class] = head
					} else {
						originAfter[node] = head
					}
					if account := q.account.Load(); account != nil && account.PublicationCapacity(head.Origin) == 0 {
						continue
					}
					selectedOrigin = head.Origin
					selectedPosition = head.Origin + "\x00epoch:" + strconv.FormatUint(head.ReadinessEpoch, 10)
					if class >= 0 {
						selectedPosition += "\x00" + strconv.Itoa(class)
					}
					previous := positions[node][selectedPosition]
					if class >= 0 && previous.sequence > 0 && (previous.complete || previous.sequence != head.Sequence) {
						if native, ok := page.(*SpinePageBackend); ok {
							sequence, found, e := native.nextClassPage(ctx, head.Origin, selectionStrategy, class, uint64(previous.sequence), head.Sequence, previous.complete)
							if e != nil {
								err = e
								break
							}
							if found {
								head.Sequence = sequence
							}
						}
					}
					cursors[node] = head.Sequence
					offsets[node] = 0
					if previous.sequence == head.Sequence {
						offsets[node] = previous.slot
					}
					var event PageEvent
					event, err = page.Frame(ctx, head.Sequence)
					if errors.Is(err, sql.ErrNoRows) {
						err = nil
					} else if err == nil {
						events = []PageEvent{event}
					}
					break
				}
			}

			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_page_read", time.Since(readAt))
			}
			budget := 32

			for _, event := range events {
				if err != nil || budget == 0 {
					break
				}
				outboxAt := time.Now()
				states, e := page.FrameDeliveries(ctx, event.Sequence)
				if c := q.controller.Load(); c != nil {
					c.Measure("frontier_page_outbox_read", time.Since(outboxAt))
				}
				if e != nil {
					err = e
					break
				}
				prepareAt := time.Now()
				start := 0
				if cursors[node] == event.Sequence {
					start = offsets[node]
				}
				if start < 0 || start >= len(event.Work) {
					err = errors.New("invalid resident page cursor")
					break
				}
				end := min(start+budget, len(event.Work))
				budget -= end - start
				rows := make([]StoredRequest, 0, len(event.Work))
				refs := []string{}
				for slot := start; slot < end; slot++ {
					w := event.Work[slot]
					if w.Origin != selectedOrigin || class >= 0 && workClass(w) != class || pageSlotDone(event.Completed, slot) || w.URL == "" || w.ReadyAt > time.Now().UnixNano() {
						continue
					}
					if e = q.options.Policy.Check(w.URL); errors.Is(e, protection.ErrBlocked) {
						continue
					} else if e != nil {
						err = e
						break
					}
					if check := q.urlEligibility.Load(); check != nil {
						excluded, e := check.check(ctx, w.URL)
						if e != nil {
							err = e
							break
						}
						if excluded {
							continue
						}
					}
					clean, drop, _, cleanErr := cleanStoredRequest(StoredRequest{Work: w}, func(uri string) bool { return pageBlockedURL(q.options.Policy, uri) })
					if cleanErr != nil {
						err = cleanErr
						break
					}
					if drop {
						continue
					}
					w, e = pageWork(event, slot, q.owners[node].pageID)
					w.Source, w.Scope = clean.Work.Source, clean.Work.Scope
					if e != nil {
						err = e
						break
					}
					if q.ownerIndex(w.Site) != node {
						err = ErrFenced
						break
					}
					state := states[slot]
					if state.MessageID != "" && state.MessageID != w.MessageID {
						err = errors.New("page outbox identity changed")
						break
					}
					w.QueueAttempts = max(w.QueueAttempts, state.Attempts)
					if state.LastError != "" {
						w.LastError = q.options.Policy.FailureCause(state.LastError)
					}
					rows = append(rows, StoredRequest{Work: w, Outputs: state.Outputs, Saved: state.Saved})
					refs = append(refs, w.URL, w.Source, w.Scope)
					for _, out := range state.Outputs {
						refs = append(refs, protection.PayloadURLs(out.Message)...)
					}
				}
				if c := q.controller.Load(); c != nil {
					c.Measure("frontier_page_prepare", time.Since(prepareAt))
					c.Counter("frontier_page_scanned_slots", int64(end-start))
				}
				ownerAt := time.Now()
				if err == nil && len(rows) > 0 {
					err = q.options.Policy.GuardMany(refs, func() error {
						return q.owners[node].call(ctx, readyCommand{kind: "restore_event", context: ctx, rows: rows, cacheEpoch: room.cacheEpoch, checkCacheEpoch: true}).err
					})
				}
				if c := q.controller.Load(); c != nil {
					c.Measure("frontier_page_owner", time.Since(ownerAt))
					if err == nil {
						c.Counter("frontier_page_prepared_slots", int64(len(rows)))
					}
				}
				if err == nil {
					cursors[node] = event.Sequence
					offsets[node] = 0
					if end < len(event.Work) {
						offsets[node] = end
						break
					}
				}
			}
			if err == nil && selectedOrigin != "" {
				if len(positions[node]) >= 4096 {
					clear(positions[node])
				}
				positions[node][selectedPosition] = position{sequence: cursors[node], slot: offsets[node], complete: offsets[node] == 0}
			}

			cancel()
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_queue_refill", time.Since(began))
			}
			if err != nil && !errors.Is(err, errReadyCacheChanged) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && !errors.Is(err, protection.ErrChanged) && !errors.Is(err, protection.ErrBlocked) {
				q.failure.Store(&readyFailure{err})
			}
		}
	}
}
func (q *PagedQueue) pageDelivery(m types.Message, kind string) (Work, int, readyRequestMetadata, error) {
	a := q.delivery(m, kind, false, nil)
	if a.err != nil {
		return Work{}, 0, readyRequestMetadata{}, a.err
	}
	if a.work == nil {
		return Work{}, 0, readyRequestMetadata{}, errors.New("missing page delivery")
	}
	w := *a.work
	if w.URL == "" {
		return w, 0, readyRequestMetadata{}, nil
	}
	var ref readyRequestMetadata
	if err := json.Unmarshal([]byte(w.Extra), &ref); err != nil || ref.PageSequence < 1 || ref.PageSlot < 0 || ref.PageSlot >= 128 {
		return w, 0, ref, errors.New("invalid page delivery reference")
	}
	return w, q.ownerIndex(w.Site), ref, nil
}
func (q *PagedQueue) SaveOutputs(m types.Message, outputs []types.Message) error {
	_, node, ref, err := q.pageDelivery(m, "identify")
	if err != nil {
		return err
	}
	if err = q.backends[node].SaveDelivery(context.Background(), ref.PageSequence, ref.PageSlot, m.ID, outputs); err != nil {
		return err
	}
	return q.ReadyQueue.SaveOutputs(m, outputs)
}
func (q *PagedQueue) EndTransaction(m types.Message, success bool) error {
	w, node, ref, err := q.pageDelivery(m, "begin_end")
	if err != nil {
		q.delivery(m, "abort_end", false, nil)
		return err
	}
	if w.URL == "" {
		return q.ReadyQueue.EndTransaction(m, success)
	}
	m.LastError = q.options.Policy.FailureCause(m.LastError)
	w.LastError = m.LastError
	finish := func() error {
		if !success && m.Attempts+1 >= q.options.MaxAttempts {
			return q.backends[node].FailDelivery(context.Background(), ref.PageSequence, ref.PageSlot, m.ID, w, m.Attempts+1)
		}
		if success {
			_, err := q.backends[node].Complete(context.Background(), ref.PageSequence, []int{ref.PageSlot})
			return err
		}
		if native, ok := q.backends[node].(*SpinePageBackend); ok {
			return native.retryDeliveryCause(context.Background(), ref.PageSequence, ref.PageSlot, m.ID, m.Attempts+1, m.LastError)
		}
		return q.backends[node].RetryDelivery(context.Background(), ref.PageSequence, ref.PageSlot, m.ID, m.Attempts+1)
	}
	for {
		err = finish()
		if errors.Is(err, protection.ErrBlocked) && q.options.Policy.Check(w.URL) == nil {
			m, w, err = q.cleanRetryReferences(m, w, node, ref)
			if err == nil {
				err = finish()
			}
		}
		// A late destination block cancels every attempt, including early retries.
		// Cleanup may already have removed its page, so cancellation also settles
		// a missing-page error rather than leaving the worker's ownership held.
		// Commit that cancellation before releasing the resident lease and permit.
		if err != nil && errors.Is(q.options.Policy.Check(w.URL), protection.ErrBlocked) {
			_, err = q.backends[node].Complete(context.Background(), ref.PageSequence, []int{ref.PageSlot})
		}
		if !errors.Is(err, protection.ErrChanged) {
			break
		}
		// Cleanup may invalidate the snapshot prepared for this acknowledgment.
		// Refresh it without abandoning the delivery or its execution permit.
		// Preserve any referrer sanitization already performed above.
		if q.pageClosing.Load() {
			err = ErrClosed
			break
		}
	}
	if err != nil {
		q.delivery(m, "abort_end", false, nil)
		return err
	}
	return q.ReadyQueue.EndTransaction(m, success)
}
func (q *PagedQueue) Counts() (map[string]int64, error) {
	if q.pageClosing.Load() {
		<-q.pageClosed
		final := q.stoppedCounts.Load()
		if final == nil {
			return nil, ErrClosed
		}
		copy := make(map[string]int64, len(final.counts))
		for key, value := range final.counts {
			copy[key] = value
		}
		return copy, final.err
	}
	out, err := q.ReadyQueue.Counts()
	if err != nil {
		return nil, err
	}
	return q.pageCounts(out)
}

func (q *PagedQueue) pageCounts(out map[string]int64) (map[string]int64, error) {
	out["resident_pending"] = out["pending"]
	var pending, completed, purged, failed int64
	for _, page := range q.backends {
		c, e := page.Counters(context.Background())
		if e != nil {
			return nil, e
		}

		pending += c["pending"]
		completed += c["completed"]
		purged += c["purged"]
		failed += c["failed"]
		out["dispatched"] += c["dispatched"]
	}
	out["pending"] = max(int64(0), pending-out["leased"])
	out["completed"], out["purged"], out["failed"] = completed, purged, failed
	out["pending_and_active"] = pending
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			view := native.Store.view.Load()
			out["routing_pending"] += int64(view.RoutingRecords)
			// Durable discoveries remain pending even when execution stops before
			// their routing continuation admits them into destination pages.
			out["deferred_discoveries"] += int64(view.RoutingWork)
		}
	}
	out["terminal_outcomes"] = completed + failed
	if q.dispatchAdmission.Load() != nil {
		out["dispatched"] = q.dispatches.Load()
	}
	return out, nil
}
func (q *PagedQueue) Len() int64 {
	c, err := q.Counts()
	if err != nil {
		return -1
	}
	return c["pending"] + c["leased"] + c["routing_pending"]
}

func pageBlockedURL(policy *protection.Policy, raw string) bool {
	text := strings.ToLower(strings.TrimSpace(raw))
	return (strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://")) && errors.Is(policy.Check(raw), protection.ErrBlocked)
}
func (q *PagedQueue) PurgeMatching(ctx context.Context, match func(string) bool) error {
	if match == nil {
		return errors.New("purge matcher required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			if err := native.Store.cleanInactiveColdSnapshot(); err != nil {
				return err
			}
		}
	}
	for _, owner := range q.owners {
		if a := owner.call(ctx, readyCommand{kind: "clear_history"}); a.err != nil {
			return a.err
		}
		var cursor uint64
		for {
			a := owner.call(ctx, readyCommand{kind: "purge_active", match: match, cursor: cursor})
			if a.err != nil {
				return a.err
			}
			cursor = a.cursor
			if a.done {
				break
			}
		}
	}
	if err := q.cleanNativeProjection(ctx, match, true); err != nil {
		return err
	}
	for _, page := range q.backends {
		var cursor int64
		for {
			next, scanned, _, _, done, err := page.Cleanup(ctx, cursor, match, true)
			if err != nil {
				return err
			}
			q.noteNativeCleanup(ctx, cleanupFrames, int64(scanned))
			cursor = next
			if done {
				break
			}
		}
	}
	for _, page := range q.backends {
		var seq int64
		slot := -1
		for {
			next, at, scanned, done, err := page.CleanupFailed(ctx, seq, slot, match, true)
			if err != nil {
				return err
			}
			q.noteNativeCleanup(ctx, cleanupFrames, int64(scanned))
			seq, slot = next, at
			if done {
				break
			}
		}
	}

	if err := q.cleanNativeColdMetadata(ctx, match, true); err != nil {
		return err
	}

	// Unleased heads are rebuildable. Invalidating them also removes sanitized
	// redirects/source references that raced a pre-cleanup read.
	for _, owner := range q.owners {
		if a := owner.call(ctx, readyCommand{kind: "invalidate_pending"}); a.err != nil {
			return a.err
		}
	}
	q.signal()
	if q.options.CaptureDerived {
		return errors.New("page cleanup finished; immutable input captures require separate cleanup")
	}
	return nil
}
func (q *PagedQueue) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	for _, page := range q.backends {
		var cursor int64
		for {
			next, _, _, _, done, err := page.Cleanup(ctx, cursor, match, false)
			if err != nil {
				return err
			}
			cursor = next
			if done {
				break
			}
		}
	}
	for _, page := range q.backends {
		var seq int64
		slot := -1
		for {
			next, at, _, done, err := page.CleanupFailed(ctx, seq, slot, match, false)
			if err != nil {
				return err
			}
			seq, slot = next, at
			if done {
				break
			}
		}
	}

	for _, owner := range q.owners {
		var cursor uint64
		for {
			a := owner.call(ctx, readyCommand{kind: "verify_active", match: match, cursor: cursor})
			if a.err != nil {
				return a.err
			}
			cursor = a.cursor
			if a.done {
				break
			}
		}
	}
	if err := q.cleanNativeProjection(ctx, match, false); err != nil {
		return err
	}
	if err := q.cleanNativeColdMetadata(ctx, match, false); err != nil {
		return err
	}
	if q.options.CaptureDerived {
		return errors.New("input capture cleanup has not been verified")
	}
	return nil
}

func (q *PagedQueue) Failed(offset, limit int) ([]queue.FailedRecord, error) {
	if offset < 0 || limit < 1 || limit > 200 {
		return nil, errors.New("invalid failed record bounds")
	}
	out := []queue.FailedRecord{}
	for node, page := range q.backends {
		counts, err := page.Counters(context.Background())
		if err != nil {
			return nil, err
		}
		if int64(offset) >= counts["failed"] {
			offset -= int(counts["failed"])
			continue
		}
		rows, err := page.Failed(context.Background(), offset, limit-len(out))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			row.ID = strconv.Itoa(node) + "/" + row.ID
			out = append(out, row)
		}
		offset = 0
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
func (q *PagedQueue) Recover(id string, recrawl bool) error {
	prefix, key, ok := strings.Cut(id, "/")
	if !ok {
		return errors.New("invalid page recovery identity")
	}
	node, err := strconv.Atoi(prefix)
	if err != nil || node < 0 || node >= len(q.backends) {
		return errors.New("invalid page recovery owner")
	}
	a, b, ok := strings.Cut(key, ":")
	if !ok {
		return errors.New("invalid page recovery slot")
	}
	seq, e := strconv.ParseInt(a, 10, 64)
	slot, e2 := strconv.Atoi(b)
	if e != nil || e2 != nil || seq < 1 || slot < 0 || slot >= 128 {
		return errors.New("invalid page recovery slot")
	}
	if err = q.backends[node].RecoverFailed(context.Background(), seq, slot, recrawl); err != nil {
		return err
	}
	q.signal()
	return nil
}

func (q *PagedQueue) SetOriginAdmission(controller *flow.Controller, local, window, hard int) {
	for _, page := range q.backends {
		page.SetController(controller)
	}
	q.ReadyQueue.SetOriginAdmission(controller, local, window, hard)
}
