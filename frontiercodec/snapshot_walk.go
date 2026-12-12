package frontiercodec

// Closed-owner copies and audits use one committed iterator instead of opening
// a full-history iterator for every 128 records. This is not a worker interface.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"

	"github.com/cockroachdb/pebble/v2"
	"github.com/dgraph-io/badger/v3"
)

type snapshotWalk struct {
	proof TransferProof
	page  []Record
	bytes int
	visit func([]Record) error
	hash  hash.Hash
}

func newSnapshotWalk(visit func([]Record) error) *snapshotWalk {
	return &snapshotWalk{visit: visit, hash: sha256.New()}
}

func (w *snapshotWalk) add(key, value []byte) error {
	digestRecord(w.hash, Record{key, value})
	w.proof.Records++
	w.proof.Bytes += int64(len(key) + len(value))
	if w.visit == nil {
		return nil
	}
	// The iterator owns its buffers. A delivery gets independent bytes, with
	// at most 128 records and a 1 MiB target (one larger record is preserved).
	w.page = append(w.page, Record{append([]byte(nil), key...), append([]byte(nil), value...)})
	w.bytes += len(key) + len(value)
	if len(w.page) == 128 || w.bytes >= 1<<20 {
		return w.flush()
	}
	return nil
}

func (w *snapshotWalk) flush() error {
	if len(w.page) == 0 {
		return nil
	}
	if err := w.visit(w.page); err != nil {
		return err
	}
	w.page, w.bytes = nil, 0
	return nil
}

func (w *snapshotWalk) finish(ctx context.Context) (TransferProof, error) {
	if err := w.flush(); err != nil {
		return w.proof, err
	}
	if err := ctx.Err(); err != nil {
		return w.proof, err
	}
	w.proof.SHA256 = hex.EncodeToString(w.hash.Sum(nil))
	return w.proof, nil
}

func (s *Badger) WalkSnapshot(ctx context.Context, visit func([]Record) error) (TransferProof, error) {
	w := newSnapshotWalk(visit)
	view, err := s.ReadView(ctx)
	if err != nil {
		return w.proof, err
	}
	defer view.Close()
	v := view.(*badgerReadView)
	v.snapshot.read.Lock()
	defer v.snapshot.read.Unlock()
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	it := v.tx.NewIterator(opts)
	defer it.Close()
	for it.Rewind(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return w.proof, err
		}
		item := it.Item()
		if err := item.Value(func(value []byte) error { return w.add(item.Key(), value) }); err != nil {
			return w.proof, err
		}
	}
	if err := ctx.Err(); err != nil {
		return w.proof, err
	}
	return w.finish(ctx)
}

func (s *Pebble) WalkSnapshot(ctx context.Context, visit func([]Record) error) (proof TransferProof, err error) {
	w := newSnapshotWalk(visit)
	view, err := s.ReadView(ctx)
	if err != nil {
		return w.proof, err
	}
	defer view.Close()
	v := view.(*pebbleReadView)
	it, err := v.snapshot.NewIterWithContext(ctx, &pebble.IterOptions{})
	if err != nil {
		return w.proof, err
	}
	defer func() {
		if closeErr := it.Close(); err == nil {
			err = closeErr
		}
	}()
	for valid := it.First(); valid; valid = it.Next() {
		if err := ctx.Err(); err != nil {
			return w.proof, err
		}
		if err := w.add(it.Key(), it.Value()); err != nil {
			return w.proof, err
		}
	}
	if err := it.Error(); err != nil {
		return w.proof, err
	}
	if err := ctx.Err(); err != nil {
		return w.proof, err
	}
	return w.finish(ctx)
}
