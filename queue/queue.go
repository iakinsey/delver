package queue

import (
	"context"
	"github.com/iakinsey/delver/types"
)

type Queue interface {
	Start() error
	Stop() error
	GetChannel() chan types.Message
	Put(types.Message, int) error
	Prepare() error
	EndTransaction(types.Message, bool) error
	Len() int64
}

type OutputStore interface {
	LoadOutputs(types.Message) ([]types.Message, bool, error)
	SaveOutputs(types.Message, []types.Message) error
}

// AtomicDelivery is optional. A native queue may durably transfer all outputs
// and complete its input in one commit when the destination shares its store.
// Returning false must have no effects; ordinary Queue/OutputStore implementations
// retain their existing delivery protocol. Returning true means all effects are
// durable and EndTransaction must not be called again for that delivery.
type AtomicDelivery interface {
	CommitDelivery(context.Context, types.Message, []types.Message, Queue, int) (bool, error)
}

func PutContext(ctx context.Context, q Queue, msg types.Message, priority int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if contextual, ok := q.(interface {
		PutContext(context.Context, types.Message, int) error
	}); ok {
		return contextual.PutContext(ctx, msg, priority)
	}
	return q.Put(msg, priority)
}
