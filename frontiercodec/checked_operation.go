package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"sort"
	"sync"
)

var ErrReadChanged = errors.New("prepared frontier read changed")
var ErrCheckedMutationLimit = errors.New("checked shard mutation bound exceeded")
var ErrCheckedOperationSize = errors.New("checked operation preparation byte bound exceeded")

// checkedRead pins a point or bounded range used in preparation. Missing point
// reads are significant. Digests contain no page content and avoid retaining
// another copy of large fingerprint records during preparation.
type checkedRead struct {
	Owner              Owner
	Key, After         []byte
	Limit              int // zero means point lookup
	Digest             string
	Missing            bool
	Exact              bool               `json:"-"`
	Expected           []byte             `json:"-"`
	EligibilityVersion uint64             `json:"-"`
	GuardVersion       *evidenceReadLease `json:"-"`
}
type checkedOperation struct {
	ID                 string
	Refs               []string
	Coordinator        Owner
	Parts              []ShardOperation
	Reads              []checkedRead                `json:"-"`
	EligibilityUpdates map[string]eligibilityStatus `json:"-"`
}
type checkedIntent struct {
	ID     string
	Refs   []string
	Parts  []ShardOperation
	Digest string
}

func operationDigest(parts []ShardOperation, refs []string) (string, error) {
	canonical := make([]struct {
		Shard     int
		Mutations []Mutation
	}, len(parts))
	for i, part := range parts {
		canonical[i].Shard = part.Owner.Shard
		canonical[i].Mutations = part.Mutations
	}
	sort.Slice(canonical, func(i, j int) bool { return canonical[i].Shard < canonical[j].Shard })
	locations := append([]string(nil), refs...)
	sort.Strings(locations)
	raw, err := json.Marshal(struct {
		Parts interface{}
		Refs  []string
	}{canonical, locations})
	if err != nil {
		return "", err
	}
	if len(raw) > 1<<20 {
		return "", fmt.Errorf("%w: bytes=%d limit=%d", ErrCheckedOperationSize, len(raw), 1<<20)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
func checkedReadDigest(ctx context.Context, r Reader, read checkedRead) (string, bool, error) {
	if read.Limit == 0 {
		raw, err := r.Get(ctx, read.Key)
		if errors.Is(err, ErrNotFound) {
			return "", true, nil
		}
		if err != nil {
			return "", false, err
		}
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:]), false, nil
	}
	rows, err := r.Scan(ctx, read.Key, read.After, read.Limit)
	if err != nil {
		return "", false, err
	}
	hash := sha256.New()
	for _, row := range rows {
		digestRecord(hash, row)
	}
	return hex.EncodeToString(hash.Sum(nil)), false, nil
}
func validateCheckedRead(ctx context.Context, r Reader, read checkedRead) error {
	if read.Exact && read.Limit == 0 {
		actual, err := r.Get(ctx, read.Key)
		missing := errors.Is(err, ErrNotFound)
		if err != nil && !missing {
			return err
		}
		if missing != read.Missing || !bytes.Equal(actual, read.Expected) {
			return ErrReadChanged
		}
		return nil
	}
	digest, missing, err := checkedReadDigest(ctx, r, read)
	if err != nil {
		return err
	}
	if digest != read.Digest || missing != read.Missing {
		return ErrReadChanged
	}
	return nil
}
func checkedKeys(id string) ([]byte, []byte) {
	sum := sha256.Sum256([]byte(id))
	suffix := hex.EncodeToString(sum[:])
	return []byte("native/evidence-intent/" + suffix), []byte("native/evidence-done/" + suffix)
}

// CommitCheckedOperation validates expensive preparation after taking only the
// affected physical-shard writer locks. The complete intent precedes effects;
// each shard's effects and receipt commit together. Independent shard sets do
// not share a writer mutex. Errors after intent publication fence this resource
// until reopen replays the intent; acknowledging a partial operation is forbidden.
// The resource caller must hold its existing protection write fence throughout.
func (l *Lab) commitCheckedOperation(ctx context.Context, op checkedOperation, policy *protection.Policy) error {
	if policy == nil || len(op.Refs) == 0 {
		return errors.New("checked operation requires protection owner and references")
	}
	return policy.GuardMany(op.Refs, func() error { return l.commitCheckedProtected(ctx, op) })
}
func (l *Lab) commitCheckedProtected(ctx context.Context, op checkedOperation) error {
	if l.concurrentEvidence.Load() {
		l.evidenceMaintenance.RLock()
		defer l.evidenceMaintenance.RUnlock()
	}
	if op.ID == "" || len(op.Parts) == 0 || len(op.Parts) > 8 {
		return errors.New("checked operation requires identity and 1–8 parts")
	}
	digest, err := operationDigest(op.Parts, op.Refs)
	if err != nil {
		return err
	}
	owners := map[int]Owner{op.Coordinator.Shard: op.Coordinator}
	seen := map[int]bool{}
	for _, part := range op.Parts {
		if seen[part.Owner.Shard] {
			return errors.New("duplicate checked shard part")
		}
		if len(part.Mutations) > 127 {
			return fmt.Errorf("%w: shard=%d rows=%d limit=127", ErrCheckedMutationLimit, part.Owner.Shard, len(part.Mutations))
		}
		seen[part.Owner.Shard] = true
		for _, row := range part.Mutations {
			if len(row.Key) == 0 || hasReceiptPrefix(row.Key) || bytes.HasPrefix(row.Key, []byte("native/evidence-intent/")) || bytes.HasPrefix(row.Key, []byte("native/evidence-done/")) {
				return errors.New("reserved checked mutation namespace")
			}
		}
		if old, ok := owners[part.Owner.Shard]; ok && old != part.Owner {
			return ErrStaleOwner
		}
		owners[part.Owner.Shard] = part.Owner
	}
	for _, read := range op.Reads {
		if read.Limit < 0 || read.Limit > 128 {
			return errorsLimit
		}
		if old, ok := owners[read.Owner.Shard]; ok && old != read.Owner {
			return ErrStaleOwner
		}
		owners[read.Owner.Shard] = read.Owner
	}
	unlockKeys := l.lockEvidenceKeys(op)
	defer unlockKeys()
	writers := map[int]bool{op.Coordinator.Shard: true}
	for _, part := range op.Parts {
		writers[part.Owner.Shard] = true
	}
	if l.concurrentEvidence.Load() && independentEvidenceOperation(op) {
		// Logical evidence guards protect these keys. Ordinary URL writers
		// cannot mutate them; ownership read locks still fence shard movement.
		writers = map[int]bool{}
	}
	unlock, err := l.lockCheckedOwners(owners, writers)
	if err != nil {
		return err
	}
	defer unlock()
	intentKey, doneKey := checkedKeys(op.ID)
	coordinator := l.shards[op.Coordinator.Shard].engine
	if raw, err := coordinator.Get(ctx, doneKey); err == nil {
		if string(raw) != digest {
			return errors.New("checked replay changed payload")
		}
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	// A pending intent cannot be re-prepared: it must first finish through the
	// owning resource's recovery path, retaining the exact original effects.
	if _, err = coordinator.Get(ctx, intentKey); err == nil {
		return errors.New("checked operation recovery required")
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	for _, read := range op.Reads {
		if err := l.validatePreparedRead(ctx, l.shards[read.Owner.Shard].engine, read); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(checkedIntent{ID: op.ID, Refs: op.Refs, Parts: op.Parts, Digest: digest})
	if err != nil {
		return err
	}
	if err = coordinator.Commit(ctx, []Mutation{{Record: Record{intentKey, raw}}}); err != nil {
		l.fenced.Store(true)
		return err
	}
	// Cancellation after durable intent publication must not strand a half
	// delivery. Commits remain bounded; recovery handles storage failure/crash.
	err = l.finishCheckedIntent(context.WithoutCancel(ctx), coordinator, intentKey, doneKey, checkedIntent{ID: op.ID, Refs: op.Refs, Parts: op.Parts, Digest: digest})
	if err == nil {
		l.publishEligibility(op.EligibilityUpdates)
	}
	return err
}
func (l *Lab) lockCheckedOwners(owners map[int]Owner, writers map[int]bool) (func(), error) {
	ids := make([]int, 0, len(owners))
	for id := range owners {
		if id < 0 || id >= len(l.shards) {
			return nil, ErrStaleOwner
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	locked := make([]*physicalShard, 0, len(ids))
	unlock := func() {
		for i := len(locked) - 1; i >= 0; i-- {
			if writers[locked[i].owner.Shard] {
				locked[i].write.Unlock()
			}
			locked[i].mu.RUnlock()
		}
	}
	for _, id := range ids {
		shard := l.shards[id]
		shard.mu.RLock()
		if writers[id] {
			shard.write.Lock()
		}
		locked = append(locked, shard)
		if l.closed.Load() || l.fenced.Load() || shard.owner != owners[id] {
			unlock()
			return nil, ErrStaleOwner
		}
	}
	return unlock, nil
}
func (l *Lab) finishCheckedIntent(ctx context.Context, coordinator Engine, intentKey, doneKey []byte, intent checkedIntent) error {
	if len(intent.Parts) == 0 || len(intent.Parts) > len(l.shards) {
		l.fenced.Store(true)
		return errors.New("checked intent exceeds physical owner bound")
	}
	digest, err := operationDigest(intent.Parts, intent.Refs)
	if err != nil || digest != intent.Digest {
		l.fenced.Store(true)
		return errors.New("invalid checked intent digest")
	}
	receiptKey := []byte("operation/evidence-" + familyHash([]byte(intent.ID)))
	seen := make(map[int]bool, len(intent.Parts))
	for _, part := range intent.Parts {
		if part.Owner.Shard < 0 || part.Owner.Shard >= len(l.shards) || seen[part.Owner.Shard] || l.shards[part.Owner.Shard].owner != part.Owner {
			l.fenced.Store(true)
			return ErrStaleOwner
		}
		seen[part.Owner.Shard] = true
	}
	// The durable intent already contains every effect. Each independent shard
	// can synchronously publish its effects and receipt in parallel; completion
	// still waits for ALL results before releasing ownership/protection fences.
	// No timer, weaker sync, additional acknowledgment, or storage format change.
	failures := make([]error, len(intent.Parts))
	commitPart := func(i int) {
		failures[i] = l.commitCheckedPart(ctx, intent.Parts[i], receiptKey, digest)
		if failures[i] != nil {
			l.fenced.Store(true)
		}
	}
	if len(intent.Parts) == 1 || !l.concurrentEvidence.Load() {
		for i := range intent.Parts {
			commitPart(i)
			if failures[i] != nil {
				return failures[i]
			}
		}
	} else {
		var wait sync.WaitGroup
		for i := range intent.Parts {
			wait.Add(1)
			go func(i int) { defer wait.Done(); commitPart(i) }(i)
		}
		wait.Wait()
	}
	for _, failure := range failures {
		if failure != nil {
			return failure
		}
	}
	if err = coordinator.Commit(ctx, []Mutation{{Record: Record{doneKey, []byte(digest)}}, {Record: Record{Key: intentKey}, Delete: true}}); err != nil {
		l.fenced.Store(true)
		return err
	}
	return nil
}

func (l *Lab) commitCheckedPart(ctx context.Context, part ShardOperation, receiptKey []byte, digest string) error {
	e := l.shards[part.Owner.Shard].engine
	if raw, err := e.Get(ctx, receiptKey); err == nil {
		if string(raw) != digest {
			return errors.New("checked shard receipt mismatch")
		}
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	rows := append([]Mutation(nil), part.Mutations...)
	rows = append(rows, Mutation{Record: Record{receiptKey, []byte(digest)}})
	return e.Commit(ctx, rows)
}

// recoverCheckedOperations runs under exclusive resource startup ownership,
// after opening current protection and before workers can
// acquire the lab. Interrupted intents cannot overlap later committed effects:
// their original writer locks and resource fence prohibit such admission.
func (l *Lab) recoverCheckedOperations(ctx context.Context, policy *protection.Policy) error {
	if policy == nil {
		return errors.New("checked recovery requires current protection owner")
	}
	for _, shard := range l.shards {
		for {
			rows, err := shard.engine.Scan(ctx, []byte("native/evidence-intent/"), nil, 1)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			var intent checkedIntent
			if err = json.Unmarshal(rows[0].Value, &intent); err != nil {
				return err
			}
			key, done := checkedKeys(intent.ID)
			if !bytes.Equal(key, rows[0].Key) {
				return errors.New("checked intent identity mismatch")
			}
			if len(intent.Refs) == 0 {
				return errors.New("checked recovery is missing protection references")
			}
			if err = policy.GuardMany(intent.Refs, func() error { return l.finishCheckedIntent(ctx, shard.engine, key, done, intent) }); err != nil {
				return fmt.Errorf("recover checked operation: %w", err)
			}
		}
	}
	l.fenced.Store(false)
	return nil
}
