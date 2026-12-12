package frontiercodec

import (
	"context"
	"errors"
	"sync"

	"github.com/cockroachdb/pebble/v2"
)

var errorsLimit = errors.New("scan limit must be between 1 and 128")

type Pebble struct {
	db     *pebble.DB
	commit sync.Mutex // this engine only; independent physical shards do not share it
	views  pebbleCommittedViews
}

func OpenPebble(path string, budget int64) (*Pebble, error) {
	return openPebble(path, budget, false)
}

func openPebble(path string, budget int64, readOnly bool) (*Pebble, error) {
	db, err := pebble.Open(path, &pebble.Options{
		ReadOnly:  readOnly,
		CacheSize: budget / 2, MemTableSize: uint64(budget / 8), MemTableStopWritesThreshold: 2,
		CompactionConcurrencyRange: func() (int, int) { return 1, 1 },
	})
	if err != nil {
		return nil, err
	}
	s := &Pebble{db: db}
	s.publishReadView()
	return s, nil
}
func (s *Pebble) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, closer, err := s.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), value...)
	if err := closer.Close(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *Pebble) Commit(ctx context.Context, mutations []Mutation) error {
	s.commit.Lock()
	defer s.commit.Unlock()
	batch := s.db.NewBatch()
	defer batch.Close()
	for _, m := range mutations {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if m.Delete {
			err = batch.Delete(m.Key, nil)
		} else {
			err = batch.Set(m.Key, m.Value, nil)
		}
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	s.publishReadView()
	return nil
}
func (s *Pebble) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	it, err := s.db.NewIterWithContext(ctx, &pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	start := prefix
	if len(after) > 0 {
		start = append(append([]byte(nil), after...), 0)
	}
	for valid := it.SeekGE(start); valid && len(out) < limit; valid = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, Record{append([]byte(nil), it.Key()...), append([]byte(nil), it.Value()...)})
	}
	return out, it.Error()
}
func (s *Pebble) Close() error {
	s.commit.Lock()
	defer s.commit.Unlock()
	s.closeReadViews()
	return s.db.Close()
}
