package frontiercodec

// This is a NON-DURABLE diagnostic ceiling, excluded from the production build.
// It is never a storage candidate or a substitute for recovery verification.
// The immutable captured database remains a read-only base; bounded new state
// lives in copy-on-write ordered trees. Classifiers and workers are unchanged.
import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"sync"

	"github.com/RaduBerinde/btreemap"
)

var errDiagnosticMemoryBudget = errors.New("memory-only diagnostic mutation budget exhausted")
var errDiagnosticPhysicalCleanup = errors.New("memory-only diagnostic cannot certify physical cleanup of its immutable captured base")

type diagnosticValue struct {
	value   []byte
	deleted bool
}
type diagnosticMemoryEngine struct {
	mu          sync.RWMutex
	base        Engine
	pinned      ReadView
	tree        *btreemap.BTreeMap[string, diagnosticValue]
	used, limit int64
	closed      bool
	active      sync.WaitGroup
}
type diagnosticMemoryView struct {
	owner *diagnosticMemoryEngine
	base  Reader
	tree  *btreemap.BTreeMap[string, diagnosticValue]
	once  sync.Once
}

// The diagnostic's base must not keep compacting in the background: that would
// leave database write CPU in the supposedly write-free ceiling measurement.
func OpenMemoryOnlyDiagnostic(ctx context.Context, root string, limit int64) (*Lab, error) {
	l, err := openLab(root, true)
	if err != nil {
		return nil, err
	}
	if err = l.EnableMemoryOnlyDiagnostic(ctx, limit); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// EnableMemoryOnlyDiagnostic must run before any workers. Its caller must enforce
// the fixture-only process/mount/network isolation; the experimental app does so.
func (l *Lab) EnableMemoryOnlyDiagnostic(ctx context.Context, limit int64) error {
	if l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return ErrStaleOwner
	}
	if limit < int64(len(l.shards))*(1<<20) || limit > 256<<20 {
		return errors.New("diagnostic mutation budget must be bounded, at most256MiB")
	}
	if !l.memoryOnlyDiagnostic.CompareAndSwap(false, true) {
		return errors.New("memory-only diagnostic already enabled")
	}
	for _, shard := range l.shards {
		shard.mu.Lock()
		shard.write.Lock()
		provider, ok := shard.engine.(Snapshotter)
		if !ok {
			shard.write.Unlock()
			shard.mu.Unlock()
			return errors.New("diagnostic requires pinned committed base")
		}
		pinned, err := provider.ReadView(ctx)
		if err == nil {
			shard.engine = &diagnosticMemoryEngine{base: shard.engine, pinned: pinned, tree: btreemap.New[string, diagnosticValue](32, cmp.Compare[string]), limit: limit / int64(len(l.shards))}
		}
		shard.write.Unlock()
		shard.mu.Unlock()
		if err != nil {
			return err
		}
	}
	// A later process must not resume this used workspace as if the memory
	// mutations had been persisted. Existing strict manifest decoders reject
	// this extra field. The verified fixture must be restored before reuse.
	l.manifestMu.Lock()
	manifest := l.manifest
	l.manifestMu.Unlock()
	raw, err := json.MarshalIndent(struct {
		Manifest
		MemoryOnlyDiagnostic bool `json:"memory_only_diagnostic"`
	}{manifest, true}, "", "  ")
	if err != nil {
		return err
	}
	return writeManifestBytes(l.root, raw)
}
func (s *diagnosticMemoryEngine) ReadView(ctx context.Context) (ReadView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStaleOwner
	}
	s.active.Add(1)
	return &diagnosticMemoryView{owner: s, base: s.pinned, tree: s.tree.Clone()}, nil
}
func (s *diagnosticMemoryEngine) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrStaleOwner
	}
	_, value, ok := s.tree.Get(string(key))
	if ok {
		s.mu.RUnlock()
		if value.deleted {
			return nil, ErrNotFound
		}
		return append([]byte(nil), value.value...), nil
	}
	// The owning shard prevents Close while a direct Engine read is in progress.
	s.mu.RUnlock()
	return s.pinned.Get(ctx, key)
}
func diagnosticEntryBytes(key string, value diagnosticValue) int64 {
	return int64(len(key) + len(value.value) + 128)
}
func (s *diagnosticMemoryEngine) Commit(ctx context.Context, changes []Mutation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStaleOwner
	}
	// Compute the complete final charge before changing a visible tree.
	pending := make(map[string]diagnosticValue, len(changes))
	for _, row := range changes {
		v := diagnosticValue{deleted: row.Delete}
		if !row.Delete {
			v.value = row.Value
		}
		pending[string(row.Key)] = v
	}
	used := s.used
	for key, value := range pending {
		if _, old, found := s.tree.Get(key); found {
			used -= diagnosticEntryBytes(key, old)
		}
		used += diagnosticEntryBytes(key, value)
	}
	if used > s.limit {
		return errDiagnosticMemoryBudget
	}
	next := s.tree.Clone()
	for key, value := range pending {
		value.value = append([]byte(nil), value.value...)
		next.ReplaceOrInsert(key, value)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.tree, s.used = next, used
	return nil
}
func (s *diagnosticMemoryEngine) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	view, err := s.ReadView(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return view.Scan(ctx, prefix, after, limit)
}
func (s *diagnosticMemoryEngine) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.active.Wait()
	return errors.Join(s.pinned.Close(), s.base.Close())
}
func (v *diagnosticMemoryView) Close() error { v.once.Do(func() { v.owner.active.Done() }); return nil }
func (v *diagnosticMemoryView) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, value, ok := v.tree.Get(string(key)); ok {
		if value.deleted {
			return nil, ErrNotFound
		}
		return append([]byte(nil), value.value...), nil
	}
	return v.base.Get(ctx, key)
}
func (v *diagnosticMemoryView) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	lower := btreemap.GE(string(prefix))
	if len(after) > 0 && bytes.Compare(after, prefix) >= 0 {
		lower = btreemap.GT(string(after))
	}
	upper := btreemap.Max[string]()
	if end := prefixEnd(prefix); end != nil {
		upper = btreemap.LT(string(end))
	}
	next, stop := iter.Pull2(v.tree.Ascend(lower, upper))
	defer stop()
	key, value, hasOverlay := next()
	var page []Record
	position := 0
	baseDone := false
	baseAfter := append([]byte(nil), after...)
	for len(out) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if position == len(page) && !baseDone {
			page, err = v.base.Scan(ctx, prefix, baseAfter, min(128, limit-len(out)))
			if err != nil {
				return nil, err
			}
			position = 0
			if len(page) == 0 {
				baseDone = true
			} else {
				baseAfter = append(baseAfter[:0], page[len(page)-1].Key...)
			}
		}
		hasBase := position < len(page)
		if !hasBase && !hasOverlay {
			break
		}
		var row Record
		deleted := false
		switch {
		case hasOverlay && (!hasBase || key < string(page[position].Key)):
			row = Record{[]byte(key), value.value}
			deleted = value.deleted
			key, value, hasOverlay = next()
		case hasBase && (!hasOverlay || string(page[position].Key) < key):
			row = page[position]
			position++
		default:
			row = Record{[]byte(key), value.value}
			deleted = value.deleted
			position++
			key, value, hasOverlay = next()
		}
		if !deleted {
			out = append(out, Record{append([]byte(nil), row.Key...), append([]byte(nil), row.Value...)})
		}
	}
	return out, nil
}
