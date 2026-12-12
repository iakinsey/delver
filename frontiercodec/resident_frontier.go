package frontiercodec

// ResidentFrontier connects the owner model to Delver's retained worker
// contracts. It does not embed WorkerStore or call its database selector. The
// constructor is experimental until migration/purge/maintenance integration is
// complete; no production resource constructor registers it.
import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/util"
)

type ResidentFrontier struct {
	lab       *Lab
	params    frontier.StoreParams
	policy    *protection.Policy
	detector  *Detector
	actors    []*ResidentShard
	engines   []Engine
	mailboxes []*ResidentMailbox
	manifest  Manifest
	clock     func() time.Time
	epoch     atomic.Uint64
	next      atomic.Uint64
	failure   atomic.Pointer[workerStorageFailure]
	closeOnce sync.Once
	closeErr  error
	// Capacity tickets never hold this mutex while storage, policy or workers run.
	capacity                                sync.Mutex
	active                                  int64
	sites                                   map[string]int64
	sequenceMu                              sync.Mutex
	sequenceNext, sequenceEnd, sequenceSeed uint64
}

func NewResidentFrontier(ctx context.Context, l *Lab, p frontier.StoreParams, policy *protection.Policy, detector *Detector, initial []ResidentChange, sequenceSeed uint64, budget int64) (_ *ResidentFrontier, err error) {
	if l == nil || policy == nil || budget < 1<<20 {
		return nil, errors.New("owned storage, mandatory protection and bounded working budget required")
	}
	p.ExcludedExtensions, err = util.NormalizeExtensions(strings.Join(p.ExcludedExtensions, ","))
	if err != nil {
		return nil, err
	}
	if p.MaxPending == 0 {
		p.MaxPending = 100000
	}
	if p.MaxPendingPerOrigin == 0 {
		p.MaxPendingPerOrigin = 10000
	}
	if p.MaxPending < 1 || p.MaxPendingPerOrigin < 1 {
		return nil, errors.New("invalid frontier capacity")
	}
	if p.OriginDelay < 0 {
		return nil, errors.New("negative origin delay")
	}
	if p.MaxURLs != 0 || p.MaxURLsPerOrigin != 0 || p.MaxDispatches != 0 || len(p.PatternBudgets) != 0 {
		return nil, errors.New("resident lifetime-budget migration is not ready")
	}
	if p.Retention == (frontier.Retention{}) {
		p.Retention = frontier.DefaultRetention()
	}
	if err = p.Retention.Validate(); err != nil {
		return nil, err
	}
	if p.Retention.CompletedFor != 0 || p.Retention.FailedFor != 0 || p.Retention.DedupFor != 0 || p.RevisitAfter != 0 {
		return nil, errors.New("resident finite retention/recrawl migration is not ready")
	}
	if p.Retry != nil {
		if err = p.Retry.Validate(); err != nil {
			return nil, err
		}
	}
	if p.Traps != nil {
		if err = p.Traps.Validate(); err != nil {
			return nil, err
		}
	}
	if p.RepeatedPages != nil {
		if err = p.RepeatedPages.Validate(); err != nil {
			return nil, err
		}
	}
	if detector == nil && (p.Traps != nil && p.Traps.Enabled || p.RepeatedPages != nil && p.RepeatedPages.Mode != "off") {
		return nil, errors.New("configured native detector owner is required")
	}
	if detector != nil {
		if detector.lab != l || detector.policy != policy {
			return nil, errors.New("detector must share this resource's storage and protection owner")
		}
		if !reflect.DeepEqual(p.Traps, detector.analyzer.Traps) || p.RepeatedPages != nil && !reflect.DeepEqual(*p.RepeatedPages, detector.analyzer.Repeated) || p.RepeatedPages == nil && detector.analyzer.Repeated.Mode != "off" {
			return nil, errors.New("detector settings differ from frontier configuration")
		}
	}
	// Resolve durable cross-owner metadata intents before request actors or
	// workers can observe their receipts. Policy may reject stale blocked data.
	if err = l.recoverCheckedOperations(ctx, policy); err != nil {
		return nil, err
	}
	l.manifestMu.Lock()
	m := *l.manifestViewLocked()
	l.manifestMu.Unlock()
	if m.Engine != "pebble" && m.Engine != "badger" {
		return nil, errors.New("resident integration requires its owned key/value codec; normalized SQLite is unsupported")
	}
	s := &ResidentFrontier{lab: l, params: p, policy: policy, detector: detector, manifest: m, sites: map[string]int64{}, sequenceSeed: sequenceSeed}
	successful := false
	defer func() {
		if !successful {
			for _, actor := range s.actors {
				actor.Close()
			}
		}
	}()
	groups := make([][]ResidentChange, len(m.Owners))
	for _, change := range initial {
		owner, e := m.RouteCanonicalSite(change.Row.Site)
		if e != nil {
			return nil, e
		}
		groups[owner.Shard] = append(groups[owner.Shard], change)
	}
	pool := NewResidentMemory(budget)
	if detector != nil && detector.trapCatalog != nil {
		c := detector.trapCatalog
		c.mu.Lock()
		if len(c.cache) != 0 {
			c.mu.Unlock()
			return nil, errors.New("bind resident budget before detector observations")
		}
		c.pool = pool
		pool.reclaim = c.evictFor
		c.mu.Unlock()
	}

	for i, owner := range m.Owners {
		engine, e := l.ResidentOwner(owner)
		if e != nil {
			return nil, e
		}
		actor, e := OpenResidentRequestOwner(ctx, engine, m.SourceSHA256, groups[i], budget, policy, pool)
		if e != nil {
			return nil, e
		}
		s.engines = append(s.engines, engine)
		s.actors = append(s.actors, actor)
		mailbox, e := OpenResidentMailbox(ctx, l, owner, policy, 4096)
		if e != nil {
			return nil, e
		}
		s.mailboxes = append(s.mailboxes, mailbox)
	}
	// Recovery-derived active capacity is required before admitting any new URL.
	// This startup-only RAM enumeration never runs in ordinary selection/refill.
	for _, actor := range s.actors {
		sites, maximum, e := actor.activeCounts(ctx)
		if e != nil {
			return nil, e
		}
		for key, n := range sites {
			s.sites[key] += n
			s.active += n
		}
		s.sequenceSeed = max(s.sequenceSeed, maximum)
	}
	successful = true
	return s, nil
}
func (s *ResidentFrontier) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}
func (s *ResidentFrontier) owner(uri string) (Owner, *ResidentShard, error) {
	owner, err := s.manifest.RouteSite(uri)
	if err != nil {
		return Owner{}, nil, err
	}
	if owner.Shard < 0 || owner.Shard >= len(s.actors) {
		return Owner{}, nil, ErrStaleOwner
	}
	return owner, s.actors[owner.Shard], nil
}
func (s *ResidentFrontier) Health() string {
	if err := s.healthError(); err != nil {
		return err.Error()
	}
	return ""
}
func (s *ResidentFrontier) HealthError() error { return s.healthError() }
func (s *ResidentFrontier) healthError() error {
	if f := s.failure.Load(); f != nil {
		return f.err
	}
	if s.lab.closed.Load() || s.lab.fenced.Load() {
		return ErrStaleOwner
	}
	return nil
}
func (s *ResidentFrontier) Close() error {
	s.closeOnce.Do(func() {
		for _, actor := range s.actors {
			actor.Close()
		}
		if s.detector != nil && s.detector.trapCatalog != nil {
			s.detector.trapCatalog.close()
		}
		s.closeErr = s.lab.Close()
	})
	return s.closeErr
}
func (s *ResidentFrontier) CleanupInterval() time.Duration {
	if s.params.Retention.CleanupInterval == 0 {
		return 5 * time.Minute
	}
	return time.Duration(s.params.Retention.CleanupInterval)
}
func (s *ResidentFrontier) ExcludedFileExtensions() []string {
	return append([]string(nil), s.params.ExcludedExtensions...)
}
func residentOperation(kind string, rows []frontier.Candidate) string {
	text := kind
	for _, row := range rows {
		text += fmt.Sprintf("\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d", row.Request.URI, row.Request.RequestID, row.Request.FrontierGeneration, row.Request.Attempt, row.Request.Depth, row.Request.Hops)
	}
	return kind + "/" + familyHash([]byte(text))
}
