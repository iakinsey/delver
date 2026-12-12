package frontiercodec

// Resident owner handles reuse the existing physical-shard manifest and fencing.
// They do not expose the raw engine beyond its ownership epoch. Reads pin only
// that physical owner; independent shards do not share a publication writer.
import (
	"context"
	"sync"
)

type residentOwnerEngine struct {
	lab   *Lab
	owner Owner
}

func (l *Lab) ResidentOwner(owner Owner) (Engine, error) {
	e := &residentOwnerEngine{l, owner}
	if err := e.ValidateOwner(); err != nil {
		return nil, err
	}
	return e, nil
}
func (e *residentOwnerEngine) ValidateOwner() error {
	if e.owner.Shard < 0 || e.owner.Shard >= len(e.lab.shards) {
		return ErrStaleOwner
	}
	s := e.lab.shards[e.owner.Shard]
	s.mu.RLock()
	defer s.mu.RUnlock()
	if e.lab.closed.Load() || e.lab.fenced.Load() || s.owner != e.owner {
		return ErrStaleOwner
	}
	return nil
}
func (e *residentOwnerEngine) Get(ctx context.Context, key []byte) (value []byte, err error) {
	err = e.lab.WithReadView(ctx, e.owner, func(r Reader) error { value, err = r.Get(ctx, key); return err })
	return
}
func (e *residentOwnerEngine) Scan(ctx context.Context, prefix, after []byte, limit int) (rows []Record, err error) {
	err = e.lab.WithReadView(ctx, e.owner, func(r Reader) error { rows, err = r.Scan(ctx, prefix, after, limit); return err })
	return
}
func (e *residentOwnerEngine) Commit(ctx context.Context, rows []Mutation) error {
	return e.lab.WithURLMutation(e.owner, func(engine Engine) error { return engine.Commit(ctx, rows) })
}
func (e *residentOwnerEngine) Close() error { return nil } // the physical group owns closure
func (e *residentOwnerEngine) ReadView(ctx context.Context) (ReadView, error) {
	if e.owner.Shard < 0 || e.owner.Shard >= len(e.lab.shards) {
		return nil, ErrStaleOwner
	}
	s := e.lab.shards[e.owner.Shard]
	s.mu.RLock()
	if e.lab.closed.Load() || e.lab.fenced.Load() || s.owner != e.owner {
		s.mu.RUnlock()
		return nil, ErrStaleOwner
	}
	provider, ok := s.engine.(Snapshotter)
	if !ok {
		s.mu.RUnlock()
		return nil, errorsLimit
	}
	view, err := provider.ReadView(ctx)
	if err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	return &residentOwnerRead{ReadView: view, unlock: s.mu.RUnlock}, nil
}

type residentOwnerRead struct {
	ReadView
	unlock func()
	once   sync.Once
	err    error
}

func (r *residentOwnerRead) Close() error {
	r.once.Do(func() { r.err = r.ReadView.Close(); r.unlock() })
	return r.err
}
func validateResidentOwner(e Engine) error {
	if owner, ok := e.(interface{ ValidateOwner() error }); ok {
		return owner.ValidateOwner()
	}
	return nil
}
