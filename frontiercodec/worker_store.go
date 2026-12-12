package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
)

// WorkerStore is the isolated worker adapter under construction. No production
// constructor registers it. URL state belongs to canonical-site shards; the
// temporary legacy evidence owner is explicit and must not be mistaken for a
// completed sharded family implementation.
type WorkerStore struct {
	observer                  atomic.Pointer[flow.Controller]
	lab                       *Lab
	params                    frontier.StoreParams
	policy                    *protection.Policy
	evidence                  *frontier.Store
	detector                  *Detector
	active                    atomic.Int64 // includes uncommitted admission tickets
	retained                  atomic.Int64
	stageNext                 atomic.Uint64
	parkNext                  atomic.Uint64
	sequenceMu                sync.Mutex // range refill only, never held for URL mutations
	sequenceNext, sequenceEnd uint64
	sequenceSeed              uint64
	clock                     func() time.Time
	identifier                func() types.UUID
	storageFailure            atomic.Pointer[workerStorageFailure]
}

type workerStorageFailure struct{ err error }

func (s *WorkerStore) HealthError() error {
	if failure := s.storageFailure.Load(); failure != nil {
		return failure.err
	}
	if s.lab != nil && s.lab.fenced.Load() {
		return ErrStaleOwner
	}
	return nil
}

func NewWorkerStore(ctx context.Context, l *Lab, p frontier.StoreParams, policy *protection.Policy, evidence *frontier.Store) (*WorkerStore, error) {
	return newWorkerStore(ctx, l, p, policy, evidence, false)
}

// NewNativeDetectorWorkerStore is an isolated experiment constructor. It is not
// registered in Delver's production resource constructors. The existing worker
// interfaces remain unchanged; native detector readiness is version-fenced.
func NewNativeDetectorWorkerStore(ctx context.Context, l *Lab, p frontier.StoreParams, policy *protection.Policy, evidence *frontier.Store) (*WorkerStore, error) {
	return newWorkerStore(ctx, l, p, policy, evidence, true)
}
func newWorkerStore(ctx context.Context, l *Lab, p frontier.StoreParams, policy *protection.Policy, evidence *frontier.Store, nativeDetector bool) (*WorkerStore, error) {
	if l == nil || policy == nil {
		return nil, errors.New("isolated native storage and protection owner required")
	}
	l.manifestMu.Lock()
	initialOwner := l.manifest.Owners[0]
	detectorFormat := l.manifest.DetectorFormat
	l.manifestMu.Unlock()
	// Reopening deliberately fences pending durable evidence intents. Ordinary
	// owned reads reject that fence, so recover under exclusive startup ownership
	// before inspecting resource markers. Current quarantine remains authoritative.
	if nativeDetector && detectorFormat == 2 && evidence != nil && l.fenced.Load() {
		if err := l.RecoverNativeEvidence(ctx, policy); err != nil {
			return nil, err
		}
	}
	if err := l.WithReadView(ctx, initialOwner, func(r Reader) error {
		_, err := r.Get(ctx, repeatedFrameRollbackKey)
		if err == nil {
			return errors.New("repeated-family rollback is incomplete")
		}
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return nil, err
	}
	if nativeDetector && (detectorFormat != 2 || evidence == nil) {
		return nil, errors.New("native detector worker requires reconciled format 2 and its retained metrics owner")
	}
	if !nativeDetector && detectorFormat != 0 {
		return nil, errors.New("native detector format requires verified activation; legacy evidence adapter refused")
	}
	if !nativeDetector {
		if err := l.WithReadView(ctx, initialOwner, func(r Reader) error {
			_, err := r.Get(ctx, []byte(detectorImportMarker))
			if err == nil {
				return errors.New("native detector import requires verified activation; legacy evidence adapter refused")
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	if p.MaxPending == 0 {
		p.MaxPending = 100000
	}
	if p.MaxPendingPerOrigin == 0 {
		p.MaxPendingPerOrigin = 10000
	}
	if p.MaxPending < 1 || p.MaxPendingPerOrigin < 1 {
		return nil, errors.New("invalid native frontier capacity")
	}
	if p.MaxURLs != 0 || p.MaxURLsPerOrigin != 0 || p.MaxDispatches != 0 || len(p.PatternBudgets) != 0 {
		return nil, errors.New("experimental worker adapter does not yet support lifetime admission budgets")
	}
	if p.OriginDelay == 0 && p.Retry == nil {
		p.OriginDelay = frontier.Lifetime(100 * time.Millisecond)
	}
	if p.Retention == (frontier.Retention{}) {
		p.Retention = frontier.DefaultRetention()
	}
	if err := p.Retention.Validate(); err != nil {
		return nil, err
	}
	if p.Retention.CompletedFor != 0 || p.Retention.FailedFor != 0 || p.Retention.DedupFor != 0 || p.RevisitAfter != 0 {
		return nil, errors.New("experimental worker adapter requires permanent retention without recrawls")
	}
	if p.Retry != nil {
		if err := p.Retry.Validate(); err != nil {
			return nil, err
		}
	}
	if evidence == nil && (p.Traps != nil && p.Traps.Enabled || p.RepeatedPages != nil && p.RepeatedPages.Mode != "off") {
		return nil, errors.New("configured detector evidence owner required")
	}
	if err := l.requireEvidenceReceiptScope(ctx, evidence); err != nil {
		return nil, err
	}
	counts, err := l.NativeCountSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	s := &WorkerStore{lab: l, params: p, policy: policy, evidence: evidence}
	if nativeDetector {
		s.detector, err = NewDetector(l, evidence.EvidenceConfiguration(), policy)
		if err != nil {
			return nil, err
		}
	}
	for _, owner := range s.owners() {
		if err = l.WithReadView(ctx, owner, func(r Reader) error {
			version, err := r.Get(ctx, []byte(dispatchedReadyKey))
			if err != nil {
				return err
			}
			if string(version) != "1" {
				return errors.New("unsupported dispatched directory")
			}
			return nil
		}); err != nil {
			return nil, errors.Join(errors.New("native dispatched-directory preparation required"), err)
		}
	}
	for _, count := range counts {
		s.active.Add(count.Active)
		s.retained.Add(count.Retained)
		if count.MaxSequence > s.sequenceSeed {
			s.sequenceSeed = count.MaxSequence
		}
	}
	if evidence != nil {
		evidence.EnableEvidenceOwner()
		legacy, err := evidence.Counts()
		if err != nil {
			return nil, err
		}
		if legacy["admitted"] < 0 {
			return nil, errors.New("negative captured sequence watermark")
		}
		if uint64(legacy["admitted"]) > s.sequenceSeed {
			s.sequenceSeed = uint64(legacy["admitted"])
		}
	}
	l.workerStarted.Store(true)
	return s, nil
}

func (s *WorkerStore) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}
func (s *WorkerStore) newID() types.UUID {
	if s.identifier != nil {
		return s.identifier()
	}
	return types.NewV4()
}

// lookup joins cold identity and hot state in one committed shard snapshot. A
// reference-only identity does not imply a URL was admitted or fetched.
func (s *WorkerStore) lookup(ctx context.Context, raw string) (Owner, CandidateRecord, bool, error) {
	uri, err := frontiermodel.Normalize(raw, "")
	if err != nil {
		return Owner{}, CandidateRecord{}, false, err
	}
	owner, err := s.lab.routeCapturedSite(site.Key(uri))
	if err != nil {
		return owner, CandidateRecord{}, false, err
	}
	var record CandidateRecord
	found := false
	err = s.lab.WithReadView(ctx, owner, func(r Reader) error {
		id, _, err := lookupIdentity(ctx, r, uri)
		if err != nil || id == 0 {
			return err
		}
		row, err := LoadPending(ctx, r, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		record, err = CandidateFromPending(row)
		found = err == nil
		return err
	})
	return owner, record, found, err
}

// ticket reserves ONLY the configured global frontier count. Execution permits
// and HTTP host pacing remain with their existing broker and gates.
func (s *WorkerStore) ticket() bool {
	for {
		if s.HealthError() != nil {
			return false
		}
		current := s.active.Load()
		if current >= int64(s.params.MaxPending) {
			return false
		}
		if s.active.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

func (s *WorkerStore) CleanupInterval() time.Duration {
	if s.params.Retention.CleanupInterval == 0 {
		return 5 * time.Minute
	}
	return time.Duration(s.params.Retention.CleanupInterval)
}

func (s *WorkerStore) Counts() (map[string]int64, error) {
	counts, err := s.lab.NativeCountSnapshot(context.Background())
	if err != nil {
		return nil, err
	}
	result := map[string]int64{}
	if s.evidence != nil {
		legacy, err := s.evidence.Counts()
		if err != nil {
			return nil, err
		}
		for _, key := range []string{"unique_html", "failed_fetches", "terminal_outcomes", "admitted", "dispatched", "retries_scheduled", "policy_skips", "cleaned"} {
			result[key] = legacy[key]
		}
	}

	for _, c := range counts {
		result["pending_and_active"] += c.Active
		result["reserved_publications"] += c.Reserved
		result["current_retained_records"] += c.Retained
		result["current_terminal_records"] += c.Terminal
		result["retry_wait"] += c.RetryWait
		result["retry_pending"] += c.RetryWait
		result["reserved"] += c.Reserved
		result["trap_parked"] += c.Parked
	}
	for _, owner := range s.owners() {
		if err := s.lab.WithReadView(context.Background(), owner, func(r Reader) error {
			for field, key := range map[string]string{"admitted": "native/admitted", "dispatched": "native/dispatched", "retries_scheduled": "native/retries-scheduled"} {
				raw, err := r.Get(context.Background(), []byte(key))
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				var n int64
				if err = json.Unmarshal(raw, &n); err != nil {
					return err
				}
				if n < 0 {
					return errors.New("negative lifetime counter")
				}
				result[field] += n
			}
			n, err := readStageCounts(context.Background(), r)
			if err == nil {
				result["deferred_discoveries"] += n.Events
				result["discovery_chunks"] += n.Chunks
			}
			return err
		}); err != nil {
			return nil, err
		}
	}
	// Do not mislabel retained rows as lifetime attempts or historical outcomes.
	return result, nil
}
