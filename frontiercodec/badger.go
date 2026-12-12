package frontiercodec

import (
	"context"
	"sync"

	"github.com/dgraph-io/badger/v3"
)

type Badger struct {
	db    *badger.DB
	views badgerCommittedViews
}

type badgerCommittedSnapshot struct {
	tx      *badger.Txn
	read    sync.Mutex
	users   int
	retired bool
}
type badgerCommittedViews struct {
	sync.Mutex
	current *badgerCommittedSnapshot
	closed  bool
	active  sync.WaitGroup
}

// Publish a committed read timestamp AFTER synchronous durability. Constructing
// a new Badger read transaction during fsync waits on its oracle watermark;
// selectors must use the last committed snapshot instead of joining that wait.
func (s *Badger) publishReadView() {
	next := s.db.NewTransaction(false)
	s.views.Lock()
	old := s.views.current
	if s.views.closed || old != nil && old.tx.ReadTs() >= next.ReadTs() {
		s.views.Unlock()
		next.Discard()
		return
	}
	s.views.current = &badgerCommittedSnapshot{tx: next}
	if old != nil {
		old.retired = true
	}
	discard := old != nil && old.users == 0
	s.views.Unlock()
	if discard {
		old.tx.Discard()
	}
}

func OpenBadger(path string, budget int64) (*Badger, error) {
	return openBadger(path, budget, false)
}

func openBadger(path string, budget int64, readOnly bool) (*Badger, error) {
	opts := badger.DefaultOptions(path).WithLogger(nil).WithSyncWrites(true).
		WithReadOnly(readOnly).
		WithMemTableSize(budget / 8).WithNumMemtables(2).
		WithBlockCacheSize(budget / 4).WithIndexCacheSize(budget / 4).
		WithValueThreshold(1024).WithValueLogFileSize(16 << 20)
	opts.BaseTableSize, opts.TableSizeMultiplier, opts.NumCompactors = budget/64, 1, 2
	db, err := badger.Open(opts)
	if err != nil {
		return nil, err
	}
	s := &Badger{db: db}
	s.publishReadView()
	return s, nil
}

func (s *Badger) Get(ctx context.Context, key []byte) (result []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err = s.db.View(func(tx *badger.Txn) error {
		item, err := tx.Get(key)
		if err == badger.ErrKeyNotFound {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		result, err = item.ValueCopy(nil)
		return err
	})
	return
}

func (s *Badger) Commit(ctx context.Context, mutations []Mutation) error {
	err := s.db.Update(func(tx *badger.Txn) error {
		for _, m := range mutations {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			if m.Delete {
				err = tx.Delete(m.Key)
			} else {
				err = tx.Set(m.Key, m.Value)
			}
			if err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	if err == nil {
		s.publishReadView()
	}
	return err
}

func (s *Badger) Scan(ctx context.Context, prefix, after []byte, limit int) (out []Record, err error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	err = s.db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix, opts.PrefetchValues = prefix, false
		it := tx.NewIterator(opts)
		defer it.Close()
		start := prefix
		if len(after) > 0 {
			start = append(append([]byte(nil), after...), 0)
		}
		for it.Seek(start); it.ValidForPrefix(prefix) && len(out) < limit; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			value, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			out = append(out, Record{it.Item().KeyCopy(nil), value})
		}
		return nil
	})
	return
}

func (s *Badger) Close() error {
	s.views.Lock()
	s.views.closed = true
	old := s.views.current
	s.views.current = nil
	if old != nil {
		old.retired = true
	}
	discard := old != nil && old.users == 0
	s.views.Unlock()
	if discard {
		old.tx.Discard()
	}
	s.views.active.Wait()
	return s.db.Close()
}
