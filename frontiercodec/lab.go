package frontiercodec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/iakinsey/delver/flow"
)

var ErrStaleOwner = errors.New("frontier shard owner is stale")

type physicalShard struct {
	mu                  sync.RWMutex
	preparationMu       sync.Mutex
	retire              sync.Mutex
	preparations        int
	preparationDraining bool
	preparationChanged  chan struct{}
	write               sync.Mutex
	owner               Owner
	engine              Engine
	idRanges            map[uint16]IDRange // bounded by the 4,096 virtual buckets; writer-owned
	metadataRangesMu    sync.Mutex
	metadataFillMu      sync.Mutex
	metadataRanges      map[uint16]IDRange
	metadataRangeOwner  Owner
}
type Lab struct {
	manifestSnapshot       *Manifest
	workerStarted          atomic.Bool
	memoryOnlyDiagnostic   atomic.Bool
	repeatedFrames         atomic.Bool
	concurrentEvidence     atomic.Bool
	groupEvidence          atomic.Bool
	memoizeURLReads        atomic.Bool
	versionEvidenceReads   atomic.Bool
	finishKnownDiscoveries atomic.Bool
	evidenceEpoch          atomic.Uint64
	evidenceEpochExhausted atomic.Bool
	evidenceMaintenance    sync.RWMutex
	eligibilityMu          sync.Mutex
	eligibility            map[string]eligibilityEntry
	eligibilityBytes       int
	eligibilityVersion     uint64
	cacheReserveBytes      int64
	observer               atomic.Pointer[flow.Controller]
	root                   string
	manifestMu             sync.Mutex
	manifest               Manifest
	shards                 []*physicalShard
	closed                 atomic.Bool
	fenced                 atomic.Bool
	lock                   *os.File
	operationMu            sync.Mutex
	operations             map[string]*operationLock
	evidenceKeys           map[string]*evidenceKeyLock
}

func Create(root string, m Manifest) (*Lab, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return nil, err
	}
	// Experiments cannot open or overwrite an existing production/capture root.
	if err := os.Mkdir(root, 0700); err != nil {
		return nil, err
	}
	l := &Lab{manifest: m, root: root}
	l.repeatedFrames.Store(m.RepeatedFrames)
	if err := l.acquireLock(true); err != nil {
		return nil, err
	}
	for _, owner := range m.Owners {
		path := filepath.Join(root, owner.Directory)
		budget := m.BudgetBytes / int64(len(m.Owners))
		var engine Engine
		var err error
		switch m.Engine {
		case "badger":
			engine, err = OpenBadger(path, budget)
		case "pebble":
			engine, err = OpenPebble(path, budget)
		case "sqlite":
			engine, err = OpenSQLite(path, budget)
		default:
			err = errors.New("unsupported engine")
		}
		if err != nil {
			l.Close()
			return nil, err
		}
		l.shards = append(l.shards, &physicalShard{owner: owner, engine: engine})
	}
	if err := WriteManifest(root, m); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Ownership is checked under the individual shard lock. Independent shards
// never wait for another shard's commit through a frontier-wide write mutex.
func (l *Lab) WithOwner(owner Owner, fn func(Engine) error) error {
	if l.concurrentEvidence.Load() {
		l.evidenceMaintenance.Lock()
		defer l.evidenceMaintenance.Unlock()
		defer l.clearEligibility()
		defer l.advanceEvidenceEpoch()
	}
	return l.withPhysicalOwner(owner, fn)
}

func (l *Lab) withPhysicalOwner(owner Owner, fn func(Engine) error) error {
	if owner.Shard < 0 || owner.Shard >= len(l.shards) {
		return ErrStaleOwner
	}
	s := l.shards[owner.Shard]
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.write.Lock()
	defer s.write.Unlock()
	if l.closed.Load() || l.fenced.Load() || s.owner != owner {
		return ErrStaleOwner
	}
	return fn(s.engine)
}

// WithReadView pins ownership and one committed database version without taking
// the shard's writer lock. A slow synchronous commit cannot hold selection behind
// it; movement and close still wait until the bounded read finishes.
func (l *Lab) WithReadView(ctx context.Context, owner Owner, fn func(Reader) error) error {
	if owner.Shard < 0 || owner.Shard >= len(l.shards) {
		return ErrStaleOwner
	}
	s := l.shards[owner.Shard]
	s.mu.RLock()
	defer s.mu.RUnlock()
	if l.closed.Load() || l.fenced.Load() || s.owner != owner {
		return ErrStaleOwner
	}
	provider, ok := s.engine.(Snapshotter)
	if !ok {
		return errors.New("engine lacks committed read views")
	}
	view, err := provider.ReadView(ctx)
	if err != nil {
		return err
	}
	defer view.Close()
	return fn(view)
}

func (l *Lab) Commit(ctx context.Context, owner Owner, mutations []Mutation) error {
	if l.concurrentEvidence.Load() && urlOnlyMutations(mutations) {
		return l.WithURLMutation(owner, func(engine Engine) error { return engine.Commit(ctx, mutations) })
	}
	return l.WithOwner(owner, func(engine Engine) error { return engine.Commit(ctx, mutations) })
}
func (l *Lab) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	var errs []error
	for _, s := range l.shards {
		s.retire.Lock()
		release, _ := s.drainPreparations(context.Background())
		s.mu.Lock()
		errs = append(errs, s.engine.Close())
		s.mu.Unlock()
		release()
		s.retire.Unlock()
	}
	l.clearEligibility()
	if l.lock != nil {
		errs = append(errs, l.lock.Close())
	}
	return errors.Join(errs...)
}

func (l *Lab) acquireLock(create bool) error {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(filepath.Join(l.root, "owner.lock"), flags, 0600)
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return err
	}
	l.lock = f
	return nil
}

func Open(root string) (*Lab, error) {
	return openLab(root, false)
}

func openLab(root string, readOnly bool) (*Lab, error) {
	return openLabWithReserve(root, readOnly, 0)
}

// OpenWithCacheReserve shares the manifest's cache allocation with bounded
// in-memory scheduling projections. It never increases the persisted budget.
func OpenWithCacheReserve(root string, reserve int64) (*Lab, error) {
	return openLabWithReserve(root, false, reserve)
}

func openLabWithReserve(root string, readOnly bool, reserve int64) (*Lab, error) {
	if reserve < 0 {
		return nil, errors.New("negative cache reservation")
	}
	l := &Lab{root: root, cacheReserveBytes: reserve}
	if err := l.acquireLock(false); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		l.Close()
		return nil, err
	}
	var manifest Manifest
	if err = decodeManifest(raw, &manifest); err != nil {
		l.Close()
		return nil, err
	}
	if err = manifest.Validate(); err != nil {
		l.Close()
		return nil, err
	}
	if manifest.BudgetBytes-reserve < 16<<20 {
		l.Close()
		return nil, errors.New("cache reservation leaves less than 16 MiB for shards")
	}
	l.setManifestLocked(manifest)
	l.repeatedFrames.Store(manifest.RepeatedFrames)
	for _, owner := range manifest.Owners {
		var e Engine
		var e2 error
		path, budget := filepath.Join(root, owner.Directory), (manifest.BudgetBytes-reserve)/int64(len(manifest.Owners))
		if readOnly {
			switch manifest.Engine {
			case "badger":
				e, e2 = openBadger(path, budget, true)
			case "pebble":
				e, e2 = openPebble(path, budget, true)
			default:
				e2 = errors.New("diagnostic read-only base requires Badger or Pebble")
			}
		} else {
			e, e2 = openEngine(manifest.Engine, path, budget)
		}
		if e2 != nil {
			l.Close()
			return nil, e2
		}
		l.shards = append(l.shards, &physicalShard{owner: owner, engine: e})
	}
	// Pending evidence operations remain fenced until the owning resource
	// supplies its current protection policy. Opening storage cannot replay them.
	for _, shard := range l.shards {
		pending, err := shard.engine.Scan(context.Background(), []byte("native/evidence-intent/"), nil, 1)
		if err != nil {
			l.Close()
			return nil, err
		}
		if len(pending) != 0 {
			l.fenced.Store(true)
		}
	}

	return l, nil
}

// Caller holds manifestMu or exclusive startup ownership. Readers share this
// immutable snapshot; copying the 4,096-entry bucket map per lookup would make
// a point query allocate an unrelated 8 KiB scheduling directory.
func (l *Lab) setManifestLocked(m Manifest) {
	l.manifest = m
	snapshot := m
	snapshot.Owners = append([]Owner(nil), m.Owners...)
	l.manifestSnapshot = &snapshot
}
func (l *Lab) manifestViewLocked() *Manifest {
	if l.manifestSnapshot == nil {
		l.setManifestLocked(l.manifest)
	}
	return l.manifestSnapshot
}
