package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"sort"
)

// bufferedEngine exists only while one shard's writer ownership is held. It
// assembles the existing bounded mutations into a single synchronous commit;
// no caller may acknowledge its intermediate Commit calls. It is not a queue.
type bufferedEngine struct {
	Engine
	writes        map[string]Mutation
	failure       error
	flushed       bool
	ownedURLReads bool
	readCache     map[string]bufferedRead
	readBytes     int
}

type bufferedRead struct {
	value  []byte
	err    error
	charge int
}

const bufferedReadBytes = 32 << 10
const bufferedReadEntries = 128

func newBufferedEngine(e Engine) *bufferedEngine {
	b := &bufferedEngine{Engine: e, writes: map[string]Mutation{}}
	switch parent := e.(type) {
	case urlMutationEngine:
		b.ownedURLReads = parent.memoize
	case *bufferedEngine:
		b.ownedURLReads = parent.ownedURLReads
	}
	return b
}
func (e *bufferedEngine) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if row, ok := e.writes[string(key)]; ok {
		if row.Delete {
			return nil, ErrNotFound
		}
		return append([]byte(nil), row.Value...), nil
	}
	// Only the authoritative URL writer can memoize these keys. Metadata is
	// deliberately excluded: independent evidence writers can change it while
	// this URL transaction is preparing. Each buffer and its children are local
	// to that ownership scope; no cached decision survives a transaction.
	cacheable := e.ownedURLReads && (bytes.HasPrefix(key, []byte("url/")) || bytes.HasPrefix(key, []byte("state/")) || bytes.HasPrefix(key, []byte("exact/")))
	if cacheable {
		if read, ok := e.readCache[string(key)]; ok {
			return bytes.Clone(read.value), read.err
		}
	}
	value, err := e.Engine.Get(ctx, key)
	if cacheable && (err == nil || errors.Is(err, ErrNotFound)) {
		charge := len(key) + len(value) + 128
		if len(e.readCache) < bufferedReadEntries && charge <= bufferedReadBytes-e.readBytes {
			if e.readCache == nil {
				e.readCache = map[string]bufferedRead{}
			}
			e.readCache[string(key)] = bufferedRead{value: bytes.Clone(value), err: err, charge: charge}
			e.readBytes += charge
		}
	}
	return value, err
}
func (e *bufferedEngine) Commit(ctx context.Context, changes []Mutation) error {
	if e.failure != nil {
		return e.failure
	}
	if e.flushed {
		return errors.New("buffer already flushed")
	}
	if err := ctx.Err(); err != nil {
		e.failure = err
		return err
	}
	for _, row := range changes {
		if len(row.Key) == 0 {
			e.failure = errors.New("empty buffered mutation key")
			return e.failure
		}
		if read, ok := e.readCache[string(row.Key)]; ok {
			delete(e.readCache, string(row.Key))
			e.readBytes -= read.charge
		}
		e.writes[string(row.Key)] = Mutation{Record: Record{append([]byte(nil), row.Key...), append([]byte(nil), row.Value...)}, Delete: row.Delete}
	}
	if len(e.writes) > 4096 {
		e.failure = errors.New("bounded shard transaction exceeds mutation budget")
		return e.failure
	}
	return nil
}
func (e *bufferedEngine) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	var candidates []Record
	seek := after
	for len(candidates) < limit {
		rows, err := e.Engine.Scan(ctx, prefix, seek, 128)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, changed := e.writes[string(row.Key)]; !changed {
				candidates = append(candidates, row)
			}
		}
		if len(rows) < 128 {
			break
		}
		seek = rows[len(rows)-1].Key
	}
	for _, row := range e.writes {
		if !row.Delete && bytes.HasPrefix(row.Key, prefix) && (len(after) == 0 || bytes.Compare(row.Key, after) > 0) {
			candidates = append(candidates, row.Record)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return bytes.Compare(candidates[i].Key, candidates[j].Key) < 0 })
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates, nil
}
func (e *bufferedEngine) Flush(ctx context.Context) error {
	if e.failure != nil {
		return e.failure
	}
	if e.flushed {
		return errors.New("buffer already flushed")
	}
	e.flushed = true
	changes := make([]Mutation, 0, len(e.writes))
	for _, row := range e.writes {
		changes = append(changes, row)
	}
	sort.Slice(changes, func(i, j int) bool { return bytes.Compare(changes[i].Key, changes[j].Key) < 0 })
	return e.Engine.Commit(ctx, changes)
}

func (e *bufferedEngine) Close() error {
	return errors.New("scoped transaction cannot close its owning engine")
}
