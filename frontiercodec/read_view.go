package frontiercodec

import (
	"context"
	"errors"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/dgraph-io/badger/v3"
)

type badgerReadView struct {
	tx        *badger.Txn
	snapshot  *badgerCommittedSnapshot
	owner     *Badger
	closeOnce sync.Once
}

func (s *Badger) ReadView(ctx context.Context) (ReadView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.views.Lock()
	defer s.views.Unlock()
	if s.views.closed || s.views.current == nil {
		return nil, badger.ErrDBClosed
	}
	snapshot := s.views.current
	snapshot.users++
	s.views.active.Add(1)
	return &badgerReadView{tx: snapshot.tx, snapshot: snapshot, owner: s}, nil
}
func (v *badgerReadView) Close() error {
	v.closeOnce.Do(func() {
		s := v.owner
		s.views.Lock()
		v.snapshot.users--
		discard := v.snapshot.retired && v.snapshot.users == 0
		s.views.Unlock()
		if discard {
			v.tx.Discard()
		}
		s.views.active.Done()
	})
	return nil
}
func (v *badgerReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	v.snapshot.read.Lock()
	defer v.snapshot.read.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	item, err := v.tx.Get(key)
	if err == badger.ErrKeyNotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return item.ValueCopy(nil)
}
func (v *badgerReadView) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	v.snapshot.read.Lock()
	defer v.snapshot.read.Unlock()
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	opts.PrefetchValues = false
	it := v.tx.NewIterator(opts)
	defer it.Close()
	start := prefix
	if len(after) > 0 {
		start = append(append([]byte(nil), after...), 0)
	}
	for it.Seek(start); it.ValidForPrefix(prefix) && len(out) < limit; it.Next() {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		item := it.Item()
		value, e := item.ValueCopy(nil)
		if e != nil {
			return nil, e
		}
		out = append(out, Record{item.KeyCopy(nil), value})
	}
	return out, nil
}

type pebbleReadView struct {
	snapshot  *pebble.Snapshot
	lease     *pebbleCommittedSnapshot
	owner     *Pebble
	closeOnce sync.Once
}

func (s *Pebble) ReadView(ctx context.Context) (ReadView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.views.Lock()
	defer s.views.Unlock()
	if s.views.closed || s.views.current == nil {
		return nil, pebble.ErrClosed
	}
	lease := s.views.current
	lease.users++
	s.views.active.Add(1)
	return &pebbleReadView{snapshot: lease.snapshot, lease: lease, owner: s}, nil
}
func (v *pebbleReadView) Close() error {
	var err error
	v.closeOnce.Do(func() {
		s := v.owner
		s.views.Lock()
		v.lease.users--
		discard := v.lease.retired && v.lease.users == 0
		s.views.Unlock()
		if discard {
			err = v.snapshot.Close()
		}
		s.views.active.Done()
	})
	return err
}
func (v *pebbleReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, closer, err := v.snapshot.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), raw...)
	return out, closer.Close()
}
func (v *pebbleReadView) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	it, err := v.snapshot.NewIterWithContext(ctx, &pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	start := prefix
	if len(after) > 0 {
		start = append(append([]byte(nil), after...), 0)
	}
	for valid := it.SeekGE(start); valid && len(out) < limit; valid = it.Next() {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, Record{append([]byte(nil), it.Key()...), append([]byte(nil), it.Value()...)})
	}
	return out, it.Error()
}
