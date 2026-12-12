package originfrontier

import (
	"bytes"
	"context"
	"errors"
	"sort"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
)

var spineEvidencePrefix = []byte{'Z', 0}

func spineEvidenceKey(key []byte) []byte {
	return append(bytes.Clone(spineEvidencePrefix), key...)
}

// This reader belongs to one existing owner preparation. It sees the pinned
// committed snapshot and earlier staged mutations in that same owner turn.
// It opens no second database and has no commit or acknowledgment capability.
type spineEvidenceReader struct {
	store *SpineStore
	view  *spineView
}

var _ codec.Reader = spineEvidenceReader{}

func (r spineEvidenceReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d := r.view.repeatedLookup; d != nil && repeatedDirectoryKey(key) {
		if raw, ok := d.records.Get(key); ok {
			return bytes.Clone(raw.([]byte)), nil
		}
		if bytes.HasPrefix(key, repeatedBandDirectory) || bytes.HasPrefix(key, repeatedModeDirectory) {
			return nil, codec.ErrNotFound
		}
	}
	raw, err := r.store.preparedURLValue(r.view, spineEvidenceKey(key))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, codec.ErrNotFound
	}
	return bytes.Clone(raw), nil
}

func (r spineEvidenceReader) Scan(ctx context.Context, prefix, after []byte, limit int) ([]codec.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 128 {
		return nil, errors.New("bounded evidence scan required")
	}
	if d := r.view.repeatedLookup; d != nil && (bytes.HasPrefix(prefix, repeatedBandDirectory) || bytes.HasPrefix(prefix, repeatedModeDirectory)) {
		it := d.records.Root().Iterator()
		it.SeekPrefix(prefix)
		rows := make([]codec.Record, 0, limit)
		for key, value, ok := it.Next(); ok && len(rows) < limit; key, value, ok = it.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if len(after) == 0 || bytes.Compare(key, after) > 0 {
				rows = append(rows, codec.Record{Key: bytes.Clone(key), Value: bytes.Clone(value.([]byte))})
			}
		}
		return rows, nil
	}
	lower := spineEvidenceKey(prefix)
	upper := bytes.Clone(lower)
	for i := len(upper) - 1; i >= 0; i-- {
		if upper[i] != 255 {
			upper[i]++
			upper = upper[:i+1]
			break
		}
	}
	staged := map[string][]byte{}
	if r.view.accountingWrites != nil {
		r.view.accountingWrites.Root().Walk(func(key []byte, value interface{}) bool {
			if bytes.HasPrefix(key, lower) {
				key = key[len(spineEvidencePrefix):]
				if len(after) == 0 || bytes.Compare(key, after) > 0 {
					staged[string(key)] = value.([]byte)
				}
			}
			return false
		})
	}
	it, err := r.view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	seek := lower
	if len(after) > 0 {
		seek = spineEvidenceKey(after)
	}
	rows := make([]codec.Record, 0, limit+len(staged))
	for it.SeekGE(seek); it.Valid() && len(rows) < limit; it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := it.Key()[len(spineEvidencePrefix):]
		if len(after) > 0 && bytes.Compare(key, after) <= 0 {
			continue
		}
		if _, replaced := staged[string(key)]; !replaced {
			rows = append(rows, codec.Record{Key: bytes.Clone(key), Value: bytes.Clone(it.Value())})
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	for key, value := range staged {
		if value != nil {
			rows = append(rows, codec.Record{Key: []byte(key), Value: bytes.Clone(value)})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
