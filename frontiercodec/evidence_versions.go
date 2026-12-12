package frontiercodec

// An optimistic read lease pins a logical guard's identity, not its lock.
// Preparation reads committed snapshots captured under that guard. Commit
// holds the same guard while comparing its version, avoiding another database
// read of each prepared key or structural range. Leases exist only for active
// deliveries; no history-sized version map or persistent format is introduced.
import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

const maximumEvidenceReadGuards = 4096

type evidenceReadLease struct {
	key      string
	lock     *evidenceKeyLock
	version  uint64
	epoch    uint64
	released atomic.Bool
}

func (l *Lab) advanceEvidenceEpoch() {
	if l.evidenceEpoch.Load() == ^uint64(0) {
		l.evidenceEpochExhausted.Store(true)
	} else {
		l.evidenceEpoch.Add(1)
	}
}

func (l *Lab) EnableEvidenceReadVersions() error {
	if !l.concurrentEvidence.Load() || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("evidence read versions require exclusive concurrent-evidence startup")
	}
	l.versionEvidenceReads.Store(true)
	return nil
}

func (p *evidencePreparation) enableVersionReads() {
	if !p.lab.versionEvidenceReads.Load() {
		return
	}
	// Keep maintenance ownership until all pinned physical views are closed.
	// Otherwise an administrative writer could hold maintenance while waiting
	// for our physical view, as we waited to capture another logical view.
	p.releaseMaintenance = p.lab.shareEvidenceMaintenance()
	p.versionViews = make(map[string]ReadView)
	p.versionLeases = make(map[string]*evidenceReadLease)
}

func (p *evidencePreparation) preparedView(ctx context.Context, owner Owner, key []byte) (ReadView, *evidenceReadLease, error) {
	if p.versionLeases == nil || !evidenceMutationKey(key) || p.lab.evidenceEpochExhausted.Load() {
		v, err := p.view(ctx, owner)
		return v, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if p.closed {
		return nil, nil, errors.New("evidence preparation closed")
	}
	guard := ownedEvidenceGuardKey(owner, key)
	lease := p.versionLeases[guard]
	if lease == nil {
		p.lab.operationMu.Lock()
		if p.lab.evidenceKeys == nil {
			p.lab.evidenceKeys = make(map[string]*evidenceKeyLock)
		}
		lock := p.lab.evidenceKeys[guard]
		if lock == nil && len(p.lab.evidenceKeys) < maximumEvidenceReadGuards {
			lock = &evidenceKeyLock{}
			p.lab.evidenceKeys[guard] = lock
		}
		if lock != nil {
			lock.references++
		}
		p.lab.operationMu.Unlock()
		if lock == nil {
			v, err := p.view(ctx, owner)
			return v, nil, err
		}
		lock.mu.RLock()
		lease = &evidenceReadLease{key: guard, lock: lock, version: lock.version.Load(), epoch: p.lab.evidenceEpoch.Load()}
		p.versionLeases[guard] = lease
	} else {
		lease.lock.mu.RLock()
	}
	defer lease.lock.mu.RUnlock()
	if lease.lock.exhausted.Load() || lease.lock.version.Load() != lease.version {
		return nil, nil, ErrReadChanged
	}
	id := fmt.Sprintf("%d:%s", owner.Shard, guard)
	if v := p.versionViews[id]; v != nil {
		return v, lease, nil
	}
	if owner.Shard < 0 || owner.Shard >= len(p.lab.shards) {
		return nil, nil, ErrStaleOwner
	}
	shard := p.lab.shards[owner.Shard]
	if old, pinned := p.owners[owner.Shard]; pinned {
		if old != owner {
			return nil, nil, ErrStaleOwner
		}
	} else {
		if err := p.pinVersionOwner(owner); err != nil {
			return nil, nil, err
		}
	}
	provider, ok := shard.engine.(Snapshotter)
	if !ok {
		return nil, nil, errors.New("evidence engine lacks committed views")
	}
	v, err := provider.ReadView(ctx)
	if err != nil {
		return nil, nil, err
	}
	p.versionViews[id] = v
	return v, lease, nil
}

func (p *evidencePreparation) pinVersionOwner(owner Owner) error {
	shard := p.lab.shards[owner.Shard]
	shard.preparationMu.Lock()
	defer shard.preparationMu.Unlock()
	if shard.preparationDraining || p.lab.closed.Load() || p.lab.fenced.Load() {
		return ErrStaleOwner
	}
	shard.mu.RLock()
	if shard.owner != owner {
		shard.mu.RUnlock()
		return ErrStaleOwner
	}
	shard.preparations++
	p.owners[owner.Shard] = owner
	return nil
}

func (s *physicalShard) releasePreparation() {
	s.preparationMu.Lock()
	defer s.preparationMu.Unlock()
	s.preparations--
	if s.preparations == 0 && s.preparationChanged != nil {
		close(s.preparationChanged)
		s.preparationChanged = nil
	}
}

// Movement drains active optimistic preparations before waiting on the owner
// RWMutex. Waiting directly on that mutex would prevent a checked writer from
// taking a read lock while a preparation waits for that writer's logical guard.
// Other shards and ordinary writers continue during this bounded drain.
func (s *physicalShard) drainPreparations(ctx context.Context) (func(), error) {
	s.preparationMu.Lock()
	if s.preparationDraining {
		s.preparationMu.Unlock()
		return nil, ErrStaleOwner
	}
	s.preparationDraining = true
	for s.preparations > 0 {
		if s.preparationChanged == nil {
			s.preparationChanged = make(chan struct{})
		}
		changed := s.preparationChanged
		s.preparationMu.Unlock()
		select {
		case <-ctx.Done():
			s.preparationMu.Lock()
			s.preparationDraining = false
			s.preparationMu.Unlock()
			return nil, ctx.Err()
		case <-changed:
		}
		s.preparationMu.Lock()
	}
	s.preparationMu.Unlock()
	return func() { s.preparationMu.Lock(); s.preparationDraining = false; s.preparationMu.Unlock() }, nil
}

func (lease *evidenceReadLease) validate(l *Lab, read checkedRead) error {
	if lease.released.Load() || ownedEvidenceGuardKey(read.Owner, read.Key) != lease.key ||
		lease.lock.exhausted.Load() || l.evidenceEpochExhausted.Load() ||
		lease.lock.version.Load() != lease.version || l.evidenceEpoch.Load() != lease.epoch {
		return ErrReadChanged
	}
	return nil
}

func (lease *evidenceReadLease) release(l *Lab) {
	if lease.released.Swap(true) {
		return
	}
	l.operationMu.Lock()
	defer l.operationMu.Unlock()
	lease.lock.references--
	if lease.lock.references == 0 {
		delete(l.evidenceKeys, lease.key)
	}
}
