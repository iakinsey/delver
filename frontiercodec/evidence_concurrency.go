package frontiercodec

// Isolated concurrency experiment: evidence keys retain their logical guards,
// while ordinary URL mutations keep their per-shard writer ownership. Only
// maintenance takes exclusive evidence ownership. No worker interface changes.
import (
	"bytes"
	"context"
	"errors"
	"strings"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// Scoped cleanup follows the same maintenance -> logical -> physical order as
// detector commits. Shared maintenance ownership allows unrelated evidence to
// progress; the supplied logical guards must cover every metadata mutation.
func (l *Lab) shareEvidenceMaintenance() func() {
	if !l.concurrentEvidence.Load() {
		return func() {}
	}
	l.evidenceMaintenance.RLock()
	return l.evidenceMaintenance.RUnlock
}

func (l *Lab) lockScopedEvidence(op checkedOperation) func() {
	releaseMaintenance := l.shareEvidenceMaintenance()
	releaseKeys := l.lockEvidenceKeys(op)
	return func() { l.clearEligibility(); releaseKeys(); releaseMaintenance() }
}

// A projector only removes immutable, already-delivered outbox rows. It shares
// maintenance ownership and fences precisely those keys, rather than stopping
// every evidence writer while acknowledging an unrelated projection.
func (l *Lab) withProjectionAcknowledgment(owner Owner, rows []Record, apply func(Engine) error) error {
	if !l.concurrentEvidence.Load() {
		return l.WithOwner(owner, apply)
	}
	if len(rows) > 128 || owner.Shard < 0 || owner.Shard >= len(l.shards) {
		return errors.New("bounded projection owner required")
	}
	part := ShardOperation{Owner: owner}
	for _, row := range rows {
		if !bytes.HasPrefix(row.Key, []byte("native/evidence-outbox/")) {
			return errors.New("projection acknowledgment is not an outbox deletion")
		}
		part.Mutations = append(part.Mutations, Mutation{Record: Record{Key: row.Key}, Delete: true})
	}
	l.evidenceMaintenance.RLock()
	defer l.evidenceMaintenance.RUnlock()
	unlock := l.lockEvidenceKeys(checkedOperation{Parts: []ShardOperation{part}})
	defer unlock()
	shard := l.shards[owner.Shard]
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if l.closed.Load() || l.fenced.Load() || shard.owner != owner {
		return ErrStaleOwner
	}
	return apply(shard.engine)
}

func (l *Lab) RecoverNativeEvidence(ctx context.Context, policy *protection.Policy) error {
	if l.workerStarted.Load() || l.closed.Load() || l.memoryOnlyDiagnostic.Load() {
		return errors.New("native evidence recovery requires exclusive durable startup ownership")
	}
	return l.recoverCheckedOperations(ctx, policy)
}

func (l *Lab) EnableConcurrentEvidence() error {
	if l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() || l.memoryOnlyDiagnostic.Load() {
		return errors.New("concurrent evidence requires a closed-to-workers durable native owner")
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	if l.manifest.DetectorFormat != 2 || l.manifest.Engine == "sqlite" {
		return errors.New("native detector format 2 and KV shard ownership required")
	}
	l.concurrentEvidence.Store(true)
	return nil
}

func (l *Lab) EnableEvidenceGrouping() error {
	if !l.concurrentEvidence.Load() || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("evidence grouping requires exclusive concurrent-evidence startup")
	}
	l.groupEvidence.Store(true)
	return nil
}

func (l *Lab) EnableURLReadMemoization() error {
	if !l.concurrentEvidence.Load() || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("URL read memoization requires exclusive concurrent-evidence startup")
	}
	l.memoizeURLReads.Store(true)
	return nil
}

func evidenceMutationKey(key []byte) bool {
	k := string(key)
	return strings.HasPrefix(k, "family/") || strings.HasPrefix(k, "trap/") || strings.HasPrefix(k, "repeated/") || strings.HasPrefix(k, "native/family-") || strings.HasPrefix(k, "native/evidence-") || strings.HasPrefix(k, "native/repeated-host-routing/") || strings.HasPrefix(k, eligibilityGuardPrefix) || k == "native/detector-activated"
}

func urlOnlyMutations(mutations []Mutation) bool {
	for _, mutation := range mutations {
		if evidenceMutationKey(mutation.Key) {
			return false
		}
	}
	return true
}

func independentEvidenceOperation(operation checkedOperation) bool {
	for _, read := range operation.Reads {
		if !evidenceMutationKey(read.Key) {
			return false
		}
	}
	for _, part := range operation.Parts {
		for _, mutation := range part.Mutations {
			if !evidenceMutationKey(mutation.Key) {
				return false
			}
		}
	}
	return true
}

type urlMutationEngine struct {
	Engine
	memoize bool
}

func (e urlMutationEngine) Commit(ctx context.Context, changes []Mutation) error {
	for _, change := range changes {
		if evidenceMutationKey(change.Key) {
			return errors.New("URL mutation attempted an unguarded evidence write")
		}
	}
	return e.Engine.Commit(ctx, changes)
}

func (l *Lab) WithURLMutation(owner Owner, fn func(Engine) error) error {
	return l.withPhysicalOwner(owner, func(engine Engine) error {
		if l.concurrentEvidence.Load() {
			return fn(urlMutationEngine{Engine: engine, memoize: l.memoizeURLReads.Load()})
		}
		return fn(engine)
	})
}

// All allocations reserve ordinary durable blocks through the original owner.
// The cache is bounded by virtual buckets, uses no global allocation write, and
// burns unused IDs across movement/restart instead of ever reusing an exposed ID.
func (l *Lab) takeMetadataID(ctx context.Context, uri string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	owner, err := l.routeCapturedSite(site.Key(uri))
	if err != nil {
		return 0, err
	}
	l.manifestMu.Lock()
	bucket, err := l.manifest.CanonicalSiteBucket(site.Key(uri))
	l.manifestMu.Unlock()
	if err != nil {
		return 0, err
	}
	shard := l.shards[owner.Shard]
	take := func() (int64, bool, error) {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		if l.closed.Load() || l.fenced.Load() || shard.owner != owner {
			return 0, false, ErrStaleOwner
		}
		shard.metadataRangesMu.Lock()
		defer shard.metadataRangesMu.Unlock()
		if shard.metadataRangeOwner != owner {
			shard.metadataRanges = map[uint16]IDRange{}
			shard.metadataRangeOwner = owner
		}
		block := shard.metadataRanges[bucket]
		id, ok := block.Take()
		if ok {
			shard.metadataRanges[bucket] = block
		}
		return int64(id), ok, nil
	}
	if id, ok, e := take(); e != nil || ok {
		return id, e
	}
	shard.metadataFillMu.Lock()
	defer shard.metadataFillMu.Unlock()
	if id, ok, e := take(); e != nil || ok {
		return id, e
	}
	block, err := l.ReserveIDs(ctx, owner, bucket)
	if err != nil {
		return 0, err
	}
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if l.closed.Load() || l.fenced.Load() || shard.owner != owner {
		return 0, ErrStaleOwner
	}
	shard.metadataRangesMu.Lock()
	defer shard.metadataRangesMu.Unlock()
	if shard.metadataRangeOwner != owner {
		shard.metadataRanges = map[uint16]IDRange{}
		shard.metadataRangeOwner = owner
	}
	id, ok := block.Take()
	if !ok {
		return 0, errors.New("empty durable evidence ID block")
	}
	shard.metadataRanges[bucket] = block
	return int64(id), nil
}

func (l *Lab) prepareMetadataIDs(ctx context.Context, uris ...string) (map[string]int64, error) {
	hints := map[string]int64{}
	if !l.concurrentEvidence.Load() {
		return hints, nil
	}
	for _, raw := range uris {
		if raw == "" {
			continue
		}
		uri, err := frontiermodel.Normalize(raw, "")
		if err != nil {
			return nil, err
		}
		if _, ok := hints[uri]; ok {
			continue
		}
		id, err := l.takeMetadataID(ctx, uri)
		if err != nil {
			return nil, err
		}
		hints[uri] = id
	}
	return hints, nil
}

func (s *WorkerStore) withURLTrapReadGuard(uris []string, apply func() error) error {
	if !s.lab.concurrentEvidence.Load() {
		return apply()
	}
	operation := checkedOperation{}
	seen := map[string]bool{}
	for _, uri := range uris {
		canonical := site.Key(uri)
		if canonical == "" || seen[canonical] {
			continue
		}
		seen[canonical] = true
		operation.Reads = append(operation.Reads, checkedRead{Key: []byte("trap/allow/" + canonical)}, checkedRead{Key: []byte("trap/blocked/" + canonical)})
	}
	unlock := s.lab.lockEvidenceKeys(operation)
	defer unlock()
	return apply()
}

func (s *WorkerStore) withURLMutation(owner Owner, uris []string, apply func(Engine) error) error {
	return s.withURLTrapReadGuard(uris, func() error { return s.lab.WithURLMutation(owner, apply) })
}
