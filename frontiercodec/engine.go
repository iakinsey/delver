// Package frontierlab contains isolated storage experiments. Production does not
// import this module; no worker or application queue implementation is replaced.
package frontiercodec

import (
	"context"
	"errors"
)

var ErrNotFound = errors.New("frontier record not found")

type Record struct{ Key, Value []byte }
type Mutation struct {
	Record
	Delete bool
}

// Engine owns one physical shard. Commit returns only after synchronous durable
// publication. Scan is ordered, bounded, and exclusive of a deleted seek cursor.
type Engine interface {
	Get(context.Context, []byte) ([]byte, error)
	Commit(context.Context, []Mutation) error
	Scan(context.Context, []byte, []byte, int) ([]Record, error)
	Close() error
}

func prefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

// Reader is a pinned committed version. Returned bytes belong to the caller.
type Reader interface {
	Get(context.Context, []byte) ([]byte, error)
	Scan(context.Context, []byte, []byte, int) ([]Record, error)
}
type ReadView interface {
	Reader
	Close() error
}
type Snapshotter interface {
	ReadView(context.Context) (ReadView, error)
}
