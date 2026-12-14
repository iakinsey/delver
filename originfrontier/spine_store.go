package originfrontier

// SpineStore owns the resident frontier's shard-local durable records.
// Payloads are immutable compact pages. Only active page headers are replayed
// into persistent radix trees; selecting a head never queries the database.
// Synchronous writes belong to one owner per physical shard. Readers use the
// last committed immutable view while that owner is waiting for storage.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/bits"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/google/uuid"
	radix "github.com/hashicorp/go-immutable-radix"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	dto "github.com/prometheus/client_model/go"
)

type SpinePage struct {
	Pattern                string      `json:",omitempty"`
	PatternIndexed         bool        `json:",omitempty"`
	Retry                  bool        `json:",omitempty"`
	Refs                   []SpinePage `json:",omitempty"`
	Slots                  [16]byte
	Ref                    int
	Sequence               uint64
	Origin, Site, Identity string
	Depth, Hops            int
	Repeated               bool
	ReadyAt                int64
	Count                  int
	Completed              [16]byte
}
type spineOrigin struct {
	PatternDisabled                bool
	SurveyMode                     bool
	SurveyHeads                    [4]*spineOrderTree
	Patterns                       *radix.Tree
	EligibleBreadth, EligibleDepth *spineOrderTree
	Failures                       int
	NotBefore, FailureExpires      int64
	ReadinessEpoch                 uint64
	CooldownLoaded                 bool
	Origin, Site                   string
	Breadth, Depth                 *spineOrderTree
}
type spineView struct {
	SurveyEpoch                               string
	SurveyMode                                bool
	SurveyReceipts                            bool
	SurveyHolds                               *radix.Tree
	PatternEnabled                            bool
	PatternHolds                              *radix.Tree
	Lifecycle                                 bool // Primary URL receipts may carry lifecycle-only scheduling state.
	coldRevision                              uint64
	cold                                      *coldSnapshot
	coldSealPresent                           bool
	Frozen                                    bool
	reader                                    *spineReadView
	Pages, Origins                            *radix.Tree
	ReadyOrigins                              *radix.Tree
	ClassOrigins                              [priorityClassCount]*radix.Tree
	accountingWrites                          *radix.Tree // bounded, immutable preparation state; never published
	trapHeads                                 *radix.Tree // private family heads prepared in this transaction
	repeatedLookup                            *spineRepeatedLookup
	Next, Pending, Completed, Failed, Purged  uint64
	RoutingRecords                            uint64
	RoutingTracked, RoutingWork, RoutingEdges uint64
	routingTrackFrom                          uint64
	routingAccounting                         bool
}
type spineRequest struct {
	committed         func()                   // owner-only derived-state publication, after successful Sync
	commitGuard       func(func() error) error // Every prepared member must authorize the same durable commit.
	administrative    bool
	apply             func(*spineView, *pebble.Batch) error
	retire            bool
	retireChangesView bool
	retirement        *reportRetirement
	groupable         bool
	nativeKey         string
	nativeWork        int
	nativeRows        int
	queued            time.Time
	ctx               context.Context
	identity          string
	work              []Work
	sequence          uint64
	slots             []int
	close             bool
	done              chan spineResult
}
type spineResult struct {
	pages []SpinePage
	page  SpinePage
	err   error
}

var errSpineAlreadyCommitted = errors.New("spine mutation already committed")

type SpineStore struct {
	patternIndexEnabled                                                         atomic.Bool
	clockNow                                                                    func() time.Time
	httpRetryPolicy                                                             atomic.Pointer[frontier.RetryPolicy]
	lifecyclePolicy                                                             atomic.Pointer[LifecyclePolicy]
	coldEpoch                                                                   string
	cold                                                                        *coldSnapshot
	coldRoot                                                                    string
	coldLoadFailures                                                            atomic.Int64
	readDetails                                                                 spineReadDetails
	trapResident                                                                *spineTrapResident
	routingIndexSeeks, routingPartsDecoded                                      atomic.Int64
	accountingProjection                                                        atomic.Pointer[nativeAccountingProjection]
	pendingRetirement                                                           atomic.Pointer[reportRetirement]
	token                                                                       string
	projectionReceivedSequence, projectionRetiredSequence                       atomic.Uint64
	projectionNoopPasses                                                        atomic.Int64
	projectionReceiverCalls, projectionCursorOnlyCalls                          atomic.Int64
	projectionOfferedRows, projectionOfferedEvents                              atomic.Int64
	syncOver200ms                                                               atomic.Int64
	nativeInputAttempts, nativeInputRows, nativeInputWork                       atomic.Int64
	projectionCursorNS, projectionReadNS, projectionWriteNS, projectionRetireNS atomic.Int64
	projectionDecodeAttempts, projectionDecodedRows, projectionDecodedBytes     atomic.Int64
	writesCount, waitNS, prepareNS, commitNS                                    atomic.Int64
	commitDetails                                                               spineCommitDetails
	nativePolicyGate                                                            spineReadCounts
	nativePolicyRelease                                                         spineReadCounts
	retirementGroups                                                            atomic.Int64
	completionGroupMembers                                                      atomic.Int64
	nativeGroupMembers                                                          atomic.Int64
	sourceAnalysisCombined, sourceAnalysisBudgetFallbacks                       atomic.Int64
	nativeGroupWorkBound, nativeGroupRowsBound, nativeGroupByteBound            atomic.Int64
	deliveryGroupMembers                                                        atomic.Int64
	syncCommits, retirementCommits                                              atomic.Int64
	commitBatch                                                                 func(*pebble.Batch) error
	retireBatch                                                                 func(*pebble.Batch) error
	db                                                                          *pebble.DB
	policy                                                                      *protection.Policy
	buckets                                                                     map[int]bool
	view                                                                        atomic.Pointer[spineView]
	writes                                                                      chan spineRequest
	retirements                                                                 chan spineRequest
	done                                                                        chan struct{}
	closing                                                                     atomic.Bool
	failure                                                                     atomic.Pointer[readyFailure]
}

func spineKey(prefix byte, id uint64) []byte {
	key := make([]byte, 9)
	key[0] = prefix
	binary.BigEndian.PutUint64(key[1:], id)
	return key
}
func spineOrder(page SpinePage, depth bool) []byte {
	result := make([]byte, 22)
	result[0] = byte(spinePageClass(page))
	key := result[1:]
	ready := page.ReadyAt
	binary.BigEndian.PutUint64(key, uint64(ready)^(uint64(1)<<63))
	d := uint32(page.Depth)
	if depth {
		d = ^d
	}
	binary.BigEndian.PutUint32(key[8:], d)
	binary.BigEndian.PutUint64(key[12:], page.Sequence)
	key[20] = byte(page.Ref)
	return result
}
func spineInsert(view spineView, page SpinePage) spineView {
	// A partial completion may share the prior header's slice. Clone before
	// attaching its new bitmap so older immutable reader views stay unchanged.
	page.Refs = append([]SpinePage(nil), page.Refs...)
	view.Pages, _, _ = view.Pages.Insert(spineKey('h', page.Sequence), page)
	for i := range page.Refs {
		ref := &page.Refs[i]
		pending := false
		for i, b := range ref.Slots {
			pending = pending || b&^page.Completed[i] != 0
		}
		if !pending {
			continue
		}
		ref.Completed = page.Completed
		var origin spineOrigin
		if old, ok := view.Origins.Get([]byte(ref.Origin)); ok {
			origin = old.(spineOrigin)
			// These identities belong to the active origin, not each pending
			// reference. Share their immutable strings across all its pages.
			ref.Origin, ref.Site = origin.Origin, origin.Site
		} else {
			origin = spineOrigin{Origin: ref.Origin, Site: ref.Site, Breadth: newSpineOrderTree(), Depth: newSpineOrderTree()}
		}
		origin.SurveyMode = view.SurveyMode
		origin.PatternDisabled = !view.PatternEnabled
		previous := origin
		origin = updatePatternGroup(origin, ref, true, view.PatternHolds)
		if view.SurveyHolds != nil && ref.Pattern != "" {
			if activeSurveyHold(view, ref.Origin, ref.Pattern) {
				origin = changePatternHeads(origin, originPatternGroup(origin, ref.Pattern), true)
				g := originPatternGroup(origin, ref.Pattern)
				g.SurveyHeld = true
				origin.Patterns, _, _ = origin.Patterns.Insert([]byte(ref.Pattern), g)
				origin = changePatternHeads(origin, g, false)
			}
		}
		origin.Breadth = origin.Breadth.insert(spineOrder(*ref, false), ref)
		origin.Depth = origin.Depth.insert(spineOrder(*ref, true), ref)
		origin = shareSinglePatternIndexes(origin)
		view = spineReadyDirectories(view, previous, origin)
		view.Origins, _, _ = view.Origins.Insert([]byte(ref.Origin), origin)
	}
	return view
}
func spineRemove(view spineView, page SpinePage) spineView {
	view.Pages, _, _ = view.Pages.Delete(spineKey('h', page.Sequence))
	for _, ref := range page.Refs {
		if value, ok := view.Origins.Get([]byte(ref.Origin)); ok {
			origin := value.(spineOrigin)
			previous := origin
			origin = updatePatternGroup(origin, &ref, false, view.PatternHolds)
			origin.Breadth = origin.Breadth.remove(spineOrder(ref, false))
			origin.Depth = origin.Depth.remove(spineOrder(ref, true))
			origin = shareSinglePatternIndexes(origin)
			view = spineReadyDirectories(view, previous, origin)
			if origin.Breadth.Len() == 0 {
				view.Origins, _, _ = view.Origins.Delete([]byte(ref.Origin))
			} else {
				view.Origins, _, _ = view.Origins.Insert([]byte(ref.Origin), origin)
			}
		}
	}
	return view
}
func OpenSpineStore(path, token string, buckets []int, cacheMiB int, policy *protection.Policy) (*SpineStore, error) {
	return openSpineStore(path, token, buckets, cacheMiB, policy, nil)
}

func openSpineStore(path, token string, buckets []int, cacheMiB int, policy *protection.Policy, resume *SpineHandoff) (*SpineStore, error) {
	if token == "" || policy == nil || cacheMiB < 1 || cacheMiB > 1024 || len(buckets) == 0 {
		return nil, errors.New("spine ownership, protection and bounded cache required")
	}
	owned := map[int]bool{}
	for _, bucket := range buckets {
		if bucket < 0 || bucket >= 4096 || owned[bucket] {
			return nil, errors.New("invalid spine bucket ownership")
		}
		owned[bucket] = true
	}
	budget := int64(cacheMiB) << 20
	// Pebble reserves memtable memory against CacheSize. Leave room for both
	// write buffers and read blocks; the remaining quarter belongs to family
	// lookup caches, within the same configured shard budget.
	cache := pebble.NewCache(budget * 3 / 4)
	db, err := pebble.Open(path, &pebble.Options{ErrorIfNotExists: resume != nil, Cache: cache, MemTableSize: uint64(budget / 4), MemTableStopWritesThreshold: 2, CompactionConcurrencyRange: func() (int, int) { return 1, 1 }})
	cache.Unref() // The database owns its reference after Open.
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*SpineStore, error) { db.Close(); return nil, e }
	existing, closer, e := db.Get([]byte("owner"))
	if errors.Is(e, pebble.ErrNotFound) {
		batch := db.NewBatch()
		batch.Set([]byte("owner"), []byte(token), nil)
		batch.Set([]byte("format"), []byte("resident-spine-2"), nil)
		raw, _ := json.Marshal(buckets)
		batch.Set([]byte("buckets"), raw, nil)
		err = batch.Commit(pebble.Sync)
		batch.Close()
		if err != nil {
			return fail(err)
		}
	} else if e != nil {
		return fail(e)
	} else {
		match := string(existing) == token
		closer.Close()
		if !match {
			return fail(ErrFenced)
		}
	}
	format, c, e := db.Get([]byte("format"))
	if e != nil {
		return fail(e)
	}
	formatName := string(format)
	formatVersion, supported := spineFormatVersion(format)
	c.Close()
	if !supported {
		return fail(errors.New("unsupported resident spine format"))
	}
	handoff, e := readSpineHandoff(db)
	if e != nil {
		return fail(e)
	}
	if resume != nil {
		if !handoff.Frozen || *resume != handoff {
			return fail(ErrFenced)
		}
	} else if handoff.Frozen {
		return fail(ErrFenced)
	}
	if handoff.Token != "" && handoff.Token != token || formatName == "resident-spine-7" && handoff.Token == "" {
		return fail(ErrFenced)
	}
	actual, c, e := db.Get([]byte("buckets"))
	if e != nil {
		return fail(e)
	}
	raw, _ := json.Marshal(buckets)
	same := bytes.Equal(actual, raw)
	c.Close()
	if !same {
		return fail(ErrFenced)
	}
	view := spineView{Lifecycle: formatVersion >= 24, Frozen: handoff.Frozen, Pages: radix.New(), Origins: radix.New(), Next: 1}
	if formatVersion >= 31 {
		prefix := spineEvidenceKey([]byte("trap/survey-delivery/"))
		it, err := db.NewIter(nil)
		if err != nil {
			return fail(err)
		}
		view.SurveyReceipts = it.SeekGE(prefix) && bytes.HasPrefix(it.Key(), prefix)
		err = it.Error()
		if closeErr := it.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fail(err)
		}
	}
	meta, c, e := db.Get([]byte("totals"))
	if e == nil {
		var numbers []uint64
		err = json.Unmarshal(meta, &numbers)
		c.Close()
		if err != nil {
			return fail(err)
		}
		if len(numbers) != 6 && len(numbers) != 10 {
			return fail(errors.New("unsupported spine totals"))
		}
		if (formatVersion == 19 || formatVersion == 22) && len(numbers) != 10 || formatVersion < 19 && len(numbers) == 10 {
			return fail(errors.New("routing accounting format mismatch"))
		}
		view.Next, view.Pending, view.Completed, view.Failed, view.Purged = numbers[0], numbers[1], numbers[2], numbers[3], numbers[4]
		view.RoutingRecords = numbers[5]
		if len(numbers) == 10 {
			view.routingTrackFrom, view.RoutingTracked, view.RoutingWork, view.RoutingEdges = numbers[6], numbers[7], numbers[8], numbers[9]
			view.routingAccounting = true
			if view.routingTrackFrom == 0 || view.routingTrackFrom > view.Next || view.RoutingTracked > view.RoutingRecords {
				return fail(errors.New("invalid routing work accounting"))
			}
		}
	} else if !errors.Is(e, pebble.ErrNotFound) {
		return fail(e)
	}
	if !view.routingAccounting {
		if formatName == "resident-spine-19" || formatName == "resident-spine-22" {
			return fail(errors.New("routing accounting totals missing"))
		}
		view.routingTrackFrom = view.Next
	}
	if formatName == "resident-spine-10" && view.RoutingRecords > 0 {
		return fail(errors.New("experimental routing format 10 must be drained with its matching binary before upgrading"))
	}
	view.PatternHolds, err = loadPatternHolds(db)
	view.PatternEnabled = true
	view.SurveyHolds, err = loadPatternHoldPrefix(db, "trap/survey-hold/")
	if err != nil {
		return fail(err)
	}
	if err != nil {
		return fail(err)
	}
	iter, e := db.NewIter(&pebble.IterOptions{LowerBound: []byte{'h'}, UpperBound: []byte{'i'}})
	if e != nil {
		return fail(e)
	}
	for iter.First(); iter.Valid(); iter.Next() {
		var page SpinePage
		if err = json.Unmarshal(iter.Value(), &page); err != nil {
			break
		}
		if page.Sequence == 0 || page.Count < 1 || page.Count > 128 || !owned[readyBucket(page.Site, 4096)] {
			err = errors.New("invalid spine header")
			break
		}
		view = spineInsert(view, page)
	}
	if err == nil {
		err = iter.Error()
	}
	iter.Close()
	if err != nil {
		return fail(err)
	}
	view.repeatedLookup, err = loadSpineRepeatedLookup(db, budget/8)
	if err != nil {
		return fail(err)
	}
	s := &SpineStore{clockNow: time.Now, trapResident: newSpineTrapResident(budget/8, len(owned)), token: token, db: db, policy: policy, buckets: owned, writes: make(chan spineRequest, 128), retirements: make(chan spineRequest, 1), done: make(chan struct{})}
	if raw, closer, e := db.Get([]byte("lifecycle/policy")); e == nil {
		var policy LifecyclePolicy
		err := json.Unmarshal(raw, &policy)
		closer.Close()
		if err != nil {
			return fail(err)
		}
		if err = policy.Validate(); err != nil {
			return fail(err)
		}
		s.lifecyclePolicy.Store(&policy)
	} else if !errors.Is(e, pebble.ErrNotFound) {
		return fail(e)
	}
	if raw, closer, e := db.Get(nativeRetryPolicyKey); e == nil {
		var policy frontier.RetryPolicy
		e = json.Unmarshal(raw, &policy)
		closer.Close()
		if e != nil {
			return fail(e)
		}
		if e = policy.Validate(); e != nil {
			return fail(e)
		}
		if version, ok := spineFormatVersion([]byte(formatName)); !ok || version < 25 {
			return fail(errors.New("HTTP retry policy requires native format25"))
		}
		s.httpRetryPolicy.Store(&policy)
	} else if !errors.Is(e, pebble.ErrNotFound) {
		return fail(e)
	}
	s.coldRoot = coldSnapshotRoot(path)
	s.coldEpoch = uuid.NewString()
	cold, present, coldErr := openColdSnapshot(path, token, db, policy, cacheMiB, cache)
	if coldErr != nil && !present {
		return fail(coldErr)
	}
	if coldErr != nil {
		s.coldLoadFailures.Add(1)
	}
	s.cold = cold
	view.cold = cold
	view.coldSealPresent = present
	s.commitBatch = func(batch *pebble.Batch) error { return batch.Commit(pebble.Sync) }
	s.retireBatch = func(batch *pebble.Batch) error { return batch.Commit(pebble.NoSync) }
	view.reader = newSpineReadView(db.NewSnapshot(), &s.readDetails)
	if s.httpRetryPolicy.Load() != nil {
		iter := view.Origins.Root().Iterator()
		var refs []SpinePage
		for {
			_, raw, ok := iter.Next()
			if !ok {
				break
			}
			origin := raw.(spineOrigin)
			refs = append(refs, SpinePage{Origin: origin.Origin})
			if len(refs) == 128 {
				if err = s.restoreNativeOriginStates(&view, refs); err != nil {
					break
				}
				refs = refs[:0]
			}
		}
		if err == nil {
			err = s.restoreNativeOriginStates(&view, refs)
		}
		if err != nil {
			view.reader.release()
			if s.cold != nil {
				s.cold.close()
				s.cold.releaseBudget()
			}
			return fail(err)
		}
	}
	s.view.Store(&view)
	go s.run()
	return s, nil
}
func (s *SpineStore) run() {
	defer close(s.done)
	defer s.db.Close()
	defer func() {
		if s.cold != nil {
			s.cold.close()
			// The filter remains reachable until the owner stops, including
			// after a corrupt cache was disabled during cleanup.
			s.cold.releaseBudget()
		}
	}()
	var retired []*spineReadView
	defer func() {
		v := s.view.Load()
		v.reader.release()
		<-v.reader.done
		for _, old := range retired {
			<-old.done
		}
	}()
	lastRetired := false
	var pending *spineRequest
	for {
		// Retire acknowledged metadata before another large mutation. Alternate
		// when both mailboxes have demand so cleanup cannot starve URL work.
		var request spineRequest
		preferred := s.retirements
		if lastRetired {
			preferred = s.writes
		}
		if pending != nil {
			if !lastRetired {
				select {
				case request = <-s.retirements:
				default:
					request, pending = *pending, nil
				}
			} else {
				request, pending = *pending, nil
			}
		} else {
			select {
			case request = <-preferred:
			default:
				select {
				case request = <-s.retirements:
				case request = <-s.writes:
				}
			}
		}
		lastRetired = request.retire
		if request.close {
			if err := s.checkpointColdSnapshot(); err != nil {
				// Derived acceleration is optional. Its missing/invalid seal
				// makes the next owner use primary receipts, never stale hints.
				s.cold.failures.Add(1)
				log.Printf("native receipt cache checkpoint failed: %v", err)
			}
			request.reply(spineResult{})
			return
		}
		if failure := s.failure.Load(); failure != nil {
			request.reply(spineResult{err: failure.err})
			continue
		}
		if s.view.Load().Frozen && !request.administrative {
			request.reply(spineResult{err: ErrFenced})
			continue
		}
		if err := request.ctx.Err(); err != nil {
			request.reply(spineResult{err: err})
			continue
		}
		if request.commitGuard != nil && (request.apply == nil || request.groupable || request.retire) {
			request.reply(spineResult{err: errors.New("analysis commit guard requires a native owner operation")})
			continue
		}
		prepareAt := time.Now()
		view := *s.view.Load()
		batch := s.db.NewBatch()
		result := s.prepareMutation(request, &view, batch)
		if result.err == nil {
			result.err = s.syncColdErases()
		}
		if result.err == errSpineAlreadyCommitted {
			// The authoritative owner verified the durable state. Replay and
			// racing retirement requests need no extra synchronous transaction.
			s.prepareNS.Add(time.Since(prepareAt).Nanoseconds())
			batch.Close()
			result.err = nil
			request.reply(result)
			continue
		}
		var completions []spineCompletionReply
		var nativeReplies []spineCompletionReply
		if result.err == nil && request.apply == nil && request.work == nil {
			completions, pending, result.err = s.prepareWaitingCompletions(&view, batch, len(request.slots))
		}
		if result.err == nil && request.nativeKey != "" {
			nativeReplies, pending, result.err = s.prepareWaitingInputs(&view, batch, request)
		}
		var grouped *spineRequest
		var groupedResult spineResult
		if !request.retire && (request.apply == nil || request.groupable) && result.err == nil && pending == nil {
			// No batching delay: pair retirement with one already-waiting URL
			// mutation. Separate preparation batches prevent a rejected URL
			// mutation from contaminating the retirement transaction.
			select {
			case next := <-s.retirements:
				if next.retirement != nil || next.retireChangesView || next.close || !next.retire && next.apply != nil && !next.groupable {
					pending = &next
				} else {
					nextView := *s.view.Load()
					nextBatch := s.db.NewBatch()
					groupedResult = s.prepareMutation(next, &nextView, nextBatch)
					if groupedResult.err != nil {
						if groupedResult.err == errSpineAlreadyCommitted {
							groupedResult.err = nil
						}
						next.reply(groupedResult)
						nextBatch.Close()
					} else {
						// Retirement last also preserves the newer format fence.
						result.err = applySpineBatch(batch, nextBatch)
						nextBatch.Close()
						grouped = &next
					}
				}
			default:
			}
		}
		guardRejected := false
		if result.err == nil {
			numbers := []uint64{view.Next, view.Pending, view.Completed, view.Failed, view.Purged, view.RoutingRecords}
			if view.routingAccounting {
				numbers = append(numbers, view.routingTrackFrom, view.RoutingTracked, view.RoutingWork, view.RoutingEdges)
			}
			raw, _ := json.Marshal(numbers)
			result.err = batch.Set([]byte("totals"), raw, nil)
			if result.err == nil {
				s.prepareNS.Add(time.Since(prepareAt).Nanoseconds())
				commitAt := time.Now()
				attemptedCommit := request.retire
				if request.retire {
					// Only obsolete report inputs and their physical seek cursor.
					// The receiver checkpoint is already durably committed. Losing
					// this cleanup repeats GC; it cannot lose work or its results.
					result.err = s.retireBatch(batch)
					s.retirementCommits.Add(1)
				} else {
					guards := make([]func(func() error) error, 0, 1+len(nativeReplies))
					if request.commitGuard != nil {
						guards = append(guards, request.commitGuard)
					}
					for _, reply := range nativeReplies {
						if reply.request.commitGuard != nil {
							guards = append(guards, reply.request.commitGuard)
						}
					}
					if len(guards) == 0 {
						attemptedCommit = true
						s.syncCommits.Add(1)
						result.err = s.commitBatch(batch)
					} else {
						commit := func() error {
							attemptedCommit = true
							s.syncCommits.Add(1)
							return s.commitBatch(batch)
						}
						for i := len(guards) - 1; i >= 0; i-- {
							guard, inner := guards[i], commit
							commit = func() error { return guard(inner) }
						}
						result.err = commit()
						guardRejected = !attemptedCommit
						if guardRejected && result.err == nil {
							result.err = errors.New("analysis guard did not commit its operation")
						}
					}
				}
				elapsed := time.Since(commitAt)
				s.commitNS.Add(elapsed.Nanoseconds())
				if attemptedCommit && !request.retire {
					s.commitDetails.observe(batch.CommitStats())
				}
				if attemptedCommit && !request.retire && elapsed > 200*time.Millisecond {
					s.syncOver200ms.Add(1)
				}
				if attemptedCommit {
					s.writesCount.Add(1)
				}
			}
			if result.err == nil {
				for _, reply := range append(completions, nativeReplies...) {
					if len(reply.request.nativeKey) > 0 && reply.request.nativeKey[0] == 'd' {
						s.deliveryGroupMembers.Add(1)
					} else if reply.request.nativeKey != "" {
						s.nativeGroupMembers.Add(1)
					} else {
						s.completionGroupMembers.Add(1)
					}
				}
				if grouped != nil {
					s.retirementGroups.Add(1)
				}
				previous := s.view.Load()
				view.accountingWrites = nil
				view.trapHeads = nil
				view.reader = newSpineReadView(s.db.NewSnapshot(), &s.readDetails)
				s.view.Store(&view)
				if request.committed != nil {
					request.committed()
				}
				for _, reply := range nativeReplies {
					if reply.request.committed != nil {
						reply.request.committed()
					}
				}
				previous.reader.release()
				retired = append(retired, previous.reader)
				if len(retired) >= 32 {
					keep := retired[:0]
					for _, old := range retired {
						select {
						case <-old.done:
						default:
							keep = append(keep, old)
						}
					}
					retired = keep
				}
			} else if !guardRejected {
				s.failure.Store(&readyFailure{result.err})
			}
		}
		batch.Close()
		request.reply(result)
		for _, reply := range append(completions, nativeReplies...) {
			reply.result.err = result.err
			reply.request.reply(reply.result)
		}
		if grouped != nil {
			groupedResult.err = result.err
			grouped.reply(groupedResult)
			lastRetired = false
		}
	}
}

type spineReceipt struct {
	Identity string
	Digest   [32]byte
	Pages    []uint64
}

func (s *SpineStore) prepareAppend(view *spineView, batch *pebble.Batch, identity string, work []Work) ([]SpinePage, error) {
	digest := sha256.Sum256([]byte(identity))
	receiptKey := append([]byte{'r'}, digest[:]...)
	input, err := encodePage(work)
	if err != nil {
		return nil, err
	}
	inputDigest := sha256.Sum256(input)
	existing, c, err := s.readGet(receiptKey)
	if err == nil {
		var receipt spineReceipt
		err = json.Unmarshal(existing, &receipt)
		c.Close()
		if err != nil {
			return nil, err
		}
		if receipt.Identity != identity || receipt.Digest != inputDigest {
			return nil, errors.New("spine replay changed payload")
		}
		pages := make([]SpinePage, 0, len(receipt.Pages))
		for _, id := range receipt.Pages {
			if value, ok := view.Pages.Get(spineKey('h', id)); ok {
				pages = append(pages, value.(SpinePage))
			} else {
				pages = append(pages, SpinePage{Sequence: id})
			}
		}
		return pages, nil
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return nil, err
	}
	if view.Next == 0 || view.Next >= 1<<56 {
		return nil, errors.New("spine sequence exhausted")
	}
	for _, w := range work {
		if w.Retry {
			if err := s.requirePreparedFormat(view, batch, 25); err != nil {
				return nil, err
			}
		}
	}
	for _, w := range work {
		if w.RepeatedExempt {
			if err := s.requirePreparedFormat(view, batch, 21); err != nil {
				return nil, err
			}
			break
		}
	}
	first := work[0]
	page := SpinePage{PatternIndexed: s.patternIndexEnabled.Load(), Sequence: view.Next, Identity: identity, Count: len(work), Origin: first.Origin, Site: first.Site, Depth: first.Depth, Hops: first.Hops, Repeated: first.Repeated, Retry: first.Retry, ReadyAt: first.ReadyAt}
	type groupKey struct {
		origin, site, pattern string
		depth, hops           int
		repeated, retry       bool
		ready                 int64
	}
	positions := map[groupKey]int{}
	for slot, w := range work {
		ready := w.ReadyAt
		if ready <= time.Now().UnixNano() {
			ready = 0
		}
		key := groupKey{w.Origin, w.Site, workPattern(w, page.PatternIndexed), w.Depth, w.Hops, w.Repeated, w.Retry, ready}
		index, found := positions[key]
		if !found {
			index = len(page.Refs)
			positions[key] = index
			page.Refs = append(page.Refs, SpinePage{Pattern: workPattern(w, page.PatternIndexed), Sequence: page.Sequence, Origin: w.Origin, Site: w.Site, Depth: w.Depth, Hops: w.Hops, Repeated: w.Repeated, Retry: w.Retry, ReadyAt: ready, Ref: index})
		}
		pageSetDone(&page.Refs[index].Slots, slot)
		page.Refs[index].Count++
	}
	if err = s.preparePendingActivity(view, batch, page, work); err != nil {
		return nil, err
	}
	header, _ := json.Marshal(page)
	for _, entry := range []struct{ key, value []byte }{{spineKey('p', page.Sequence), input}, {spineKey('h', page.Sequence), header}} {
		if err = batch.Set(entry.key, entry.value, nil); err != nil {
			return nil, err
		}
	}
	view.Next++
	view.Pending += uint64(len(work))
	*view = spineInsert(*view, page)
	if err = s.restoreNativeOriginStates(view, page.Refs); err != nil {
		return nil, err
	}
	receipt := spineReceipt{Identity: identity, Digest: inputDigest, Pages: []uint64{page.Sequence}}
	pages := []SpinePage{page}

	raw, _ := json.Marshal(receipt)
	if err = batch.Set(receiptKey, raw, nil); err != nil {
		return nil, err
	}
	return pages, nil
}
func (s *SpineStore) prepareComplete(view *spineView, batch *pebble.Batch, sequence uint64, slots []int) error {
	value, ok := view.Pages.Get(spineKey('h', sequence))
	if !ok {
		return nil
	}
	page := value.(SpinePage)
	old := page
	var lifecycleWork []Work
	if view.Lifecycle && s.lifecyclePolicy.Load() != nil {
		payload, e := s.preparedURLValue(view, spineKey('p', sequence))
		if e != nil {
			return e
		}
		lifecycleWork, e = decodePage(payload)
		if e != nil {
			return e
		}
		if len(lifecycleWork) != page.Count {
			return errors.New("lifecycle completion page mismatch")
		}
	}
	for _, slot := range slots {
		if err := batch.Delete(spineDeliveryKey(sequence, slot), nil); err != nil {
			return err
		}
		if slot < 0 || slot >= page.Count {
			return errors.New("spine completion outside page")
		}
		if !pageSlotDone(page.Completed, slot) {
			if view.Lifecycle && s.lifecyclePolicy.Load() != nil {
				if e := preparedURLSet(view, batch, lifecyclePendingKey(lifecycleWork[slot].URL, sequence, slot), nil); e != nil {
					return e
				}
			}
			pageSetDone(&page.Completed, slot)
			view.Pending--
			view.Completed++
		}
	}
	*view = spineRemove(*view, old)
	if pageAllDone(page.Completed, page.Count) {
		for _, key := range [][]byte{spineKey('h', sequence), spineKey('p', sequence)} {
			if err := batch.Delete(key, nil); err != nil {
				return err
			}
		}
		// The cold delivery receipt outlives active pages. A late queue replay
		// must resolve to completed page IDs rather than reinsert URL work.
		// Retention/purge owns eventual receipt removal, never head advancement.

	} else {
		raw, _ := json.Marshal(page)
		if err := batch.Set(spineKey('h', sequence), raw, nil); err != nil {
			return err
		}
		*view = spineInsert(*view, page)
		if err := s.restoreNativeOriginStates(view, page.Refs); err != nil {
			return err
		}
	}
	return nil
}
func (s *SpineStore) submit(ctx context.Context, request spineRequest) spineResult {
	request.queued = time.Now()
	request.ctx = ctx
	request.done = make(chan spineResult, 1)
	mailbox := s.writes
	if request.retire {
		mailbox = s.retirements
	}
	select {
	case <-s.done:
		return spineResult{err: ErrClosed}
	case <-ctx.Done():
		return spineResult{err: ctx.Err()}
	case mailbox <- request:
	}
	select {
	case result := <-request.done:
		return result
	case <-s.done:
		select {
		case result := <-request.done:
			return result
		default:
			return spineResult{err: ErrClosed}
		}
	}
}
func (s *SpineStore) Append(ctx context.Context, identity string, work []Work) ([]SpinePage, error) {
	if identity == "" || len(identity) > 256 || len(nativeMetadataURLs(identity)) > 0 || len(work) == 0 || len(work) > 128 {
		return nil, errors.New("bounded spine page required")
	}
	clean := append([]Work(nil), work...)
	refs := []string{}
	for i, w := range work {
		uri, err := url.Parse(w.URL)
		if err != nil || uri.User != nil || uri.Hostname() == "" || (uri.Scheme != "http" && uri.Scheme != "https") || w.Origin != uri.Scheme+"://"+uri.Host || w.Site != site.Key(w.URL) || w.Depth < 0 || w.Hops < 0 || !s.buckets[readyBucket(w.Site, 4096)] {
			return nil, errors.New("invalid spine destination")
		}
		if len(nativeMetadataURLs(w.MessageID, w.RequestID)) != 0 {
			return nil, errors.New("spine identity contains destination")
		}
		for _, ref := range []*string{&clean[i].Source, &clean[i].Scope} {
			if *ref != "" {
				if err = s.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
					*ref = ""
				} else if err != nil {
					return nil, err
				}
			}
		}
		refs = append(refs, w.URL, clean[i].Source, clean[i].Scope)
		refs = append(refs, nativeMetadataURLs(w.Extra, w.LastError)...)
	}
	var result spineResult
	err := s.policy.GuardMany(refs, func() error {
		result = s.submit(ctx, spineRequest{identity: identity, work: clean})
		return result.err
	})
	return result.pages, err
}
func (s *SpineStore) AppendUniform(ctx context.Context, identity string, work []Work) (SpinePage, error) {
	if len(work) == 0 {
		return SpinePage{}, errors.New("bounded uniform spine page required")
	}
	first := work[0]
	for _, w := range work {
		if w.Origin != first.Origin || w.Site != first.Site || w.Depth != first.Depth || w.Hops != first.Hops || w.Repeated != first.Repeated || w.Retry != first.Retry || w.ReadyAt != first.ReadyAt {
			return SpinePage{}, errors.New("uniform spine scheduling metadata required")
		}
	}
	pages, err := s.Append(ctx, identity, work)
	if err != nil {
		return SpinePage{}, err
	}
	if len(pages) != 1 {
		return SpinePage{}, errors.New("unexpected uniform spine split")
	}
	return pages[0], nil
}
func (s *SpineStore) Complete(ctx context.Context, sequence uint64, slots []int) error {
	if sequence == 0 || len(slots) == 0 || len(slots) > 128 {
		return errors.New("bounded spine completion required")
	}
	return s.submit(ctx, spineRequest{sequence: sequence, slots: append([]int(nil), slots...)}).err
}
func (s *SpineStore) Frame(ctx context.Context, sequence uint64) (PageEvent, error) {
	if err := ctx.Err(); err != nil {
		return PageEvent{}, err
	}
	view, err := s.acquireView()
	if err != nil {
		return PageEvent{}, err
	}
	defer view.reader.release()
	value, ok := view.Pages.Get(spineKey('h', sequence))
	if !ok {
		return PageEvent{}, pebble.ErrNotFound
	}
	page := value.(SpinePage)
	payload, c, err := view.reader.Get(spineKey('p', sequence))
	if err != nil {
		return PageEvent{}, err
	}
	work, err := decodePage(payload)
	c.Close()
	if err != nil {
		return PageEvent{}, err
	}
	if view.SurveyMode {
		for i, w := range work {
			if raw, ok := view.Origins.Get([]byte(w.Origin)); ok {
				o := raw.(spineOrigin)
				if o.Patterns != nil {
					if shape, e := trap.Shape(w.URL); e == nil {
						g := originPatternGroup(o, shape.Pattern)
						work[i].SurveyPriority = g.Priority
						work[i].SurveyFamily = g.Family
					}
				}
			}
		}
	}
	return PageEvent{Sequence: int64(sequence), Completed: page.Completed, Identity: page.Identity, Work: work}, nil
}
func (s *SpineStore) Head(origin string, strategy Strategy) (SpinePage, bool) {
	view := s.view.Load()
	if view.Frozen {
		return SpinePage{}, false
	}
	value, ok := view.Origins.Get([]byte(origin))
	if !ok {
		return SpinePage{}, false
	}
	entry := value.(spineOrigin)
	page, ok := spineOriginHead(entry, strategy, -1, view.PatternEnabled)
	if !ok {
		return SpinePage{}, false
	}

	return page, page.ReadyAt <= time.Now().UnixNano()
}
func (s *SpineStore) Counts() (pending, completed, pages, origins uint64) {
	view := s.view.Load()
	return view.Pending, view.Completed, uint64(view.Pages.Len()), uint64(view.Origins.Len())
}
func (s *SpineStore) Close() error {
	if s.closing.CompareAndSwap(false, true) {
		result := s.submit(context.Background(), spineRequest{close: true})
		if result.err != nil {
			return result.err
		}
	}
	<-s.done
	return nil
}
func (s *SpineStore) VerifyCounters() error {
	view := s.view.Load()
	var pending uint64
	view.Pages.Root().Walk(func(_ []byte, value interface{}) bool {
		page := value.(SpinePage)
		done := 0
		for _, b := range page.Completed {
			done += bits.OnesCount8(b)
		}
		pending += uint64(page.Count - done)
		return false
	})
	if pending != view.Pending {
		return fmt.Errorf("spine pending counter mismatch: %d != %d", pending, view.Pending)
	}
	return nil
}

func (s *SpineStore) WriteMetrics() map[string]int64 {
	out := map[string]int64{"commits": s.writesCount.Load(), "queue_wait_ns": s.waitNS.Load(), "prepare_ns": s.prepareNS.Load(), "commit_ns": s.commitNS.Load()}
	out["projection_cursor_ns"] = s.projectionCursorNS.Load()
	out["projection_read_ns"] = s.projectionReadNS.Load()
	out["projection_decode_attempts"] = s.projectionDecodeAttempts.Load()
	out["projection_decoded_rows"] = s.projectionDecodedRows.Load()
	out["projection_decoded_bytes"] = s.projectionDecodedBytes.Load()
	out["projection_write_ns"] = s.projectionWriteNS.Load()
	out["projection_retire_ns"] = s.projectionRetireNS.Load()
	out["projection_receiver_calls"] = s.projectionReceiverCalls.Load()
	out["projection_cursor_only_calls"] = s.projectionCursorOnlyCalls.Load()
	out["projection_offered_rows"] = s.projectionOfferedRows.Load()
	out["projection_offered_events"] = s.projectionOfferedEvents.Load()
	out["retirement_groups"] = s.retirementGroups.Load()
	out["completion_group_members"] = s.completionGroupMembers.Load()
	out["native_group_members"] = s.nativeGroupMembers.Load()
	out["delivery_group_members"] = s.deliveryGroupMembers.Load()
	out["synchronous_commits"] = s.syncCommits.Load()
	out["synchronous_over_200ms"] = s.syncOver200ms.Load()
	out["retirement_commits"] = s.retirementCommits.Load()
	m := s.db.Metrics()
	out["wal_bytes_in"] = int64(m.WAL.BytesIn)
	out["wal_bytes_written"] = int64(m.WAL.BytesWritten)
	out["disk_bytes"] = int64(m.DiskSpaceUsage())
	out["compaction_ns"] = int64(m.Compact.Duration)
	out["flush_count"] = m.Flush.Count
	out["wal_work_ns"] = int64(m.LogWriter.WriteThroughput.WorkDuration)
	out["wal_write_bytes"] = m.LogWriter.WriteThroughput.Bytes
	if m.LogWriter.FsyncLatency != nil {
		metric := &dto.Metric{}
		if err := m.LogWriter.FsyncLatency.Write(metric); err == nil {
			out["fsync_count"] = int64(metric.GetHistogram().GetSampleCount())
			out["fsync_sum_ns"] = int64(metric.GetHistogram().GetSampleSum())
			for i, bucket := range metric.GetHistogram().GetBucket() {
				out[fmt.Sprintf("fsync_bucket_%d_le_ns", i)] = int64(bucket.GetUpperBound())
				out[fmt.Sprintf("fsync_bucket_%d_count", i)] = int64(bucket.GetCumulativeCount())
			}
		}
	}
	return out
}

type spineReadView struct {
	snapshot *pebble.Snapshot
	details  *spineReadDetails
	refs     atomic.Int64
	done     chan struct{}
}

func newSpineReadView(snapshot *pebble.Snapshot, details ...*spineReadDetails) *spineReadView {
	v := &spineReadView{snapshot: snapshot, done: make(chan struct{})}
	if len(details) > 0 {
		v.details = details[0]
	}
	v.refs.Store(1)
	return v
}
func (v *spineReadView) release() {
	if v.refs.Add(-1) == 0 {
		v.snapshot.Close()
		close(v.done)
	}
}
func (s *SpineStore) acquireView() (*spineView, error) {
	return s.acquireSpineView(false)
}

func (s *SpineStore) acquireSpineView(allowFrozen bool) (*spineView, error) {
	for {
		if s.closing.Load() {
			return nil, ErrClosed
		}
		v := s.view.Load()
		if v.Frozen && !allowFrozen {
			return nil, ErrFenced
		}
		if v.reader.refs.Add(1) > 1 {
			return v, nil
		}
		v.reader.refs.Add(-1)
	}
}

func (request spineRequest) reply(result spineResult) {
	if request.retirement != nil {
		request.retirement.completed.Store(&reportRetirementResult{err: result.err, finished: time.Now()})
	}
	request.done <- result
}
