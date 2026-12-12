package crawler

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/types"
	"testing"
)

type routingWorkerTarget struct {
	wake  chan struct{}
	calls int
	err   error
}

func (q *routingWorkerTarget) RouteDiscoveries(ctx context.Context) (uint64, error) {
	q.calls++
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, q.err
}
func (q *routingWorkerTarget) RoutingWakeup() <-chan struct{} { return q.wake }
func TestRoutingWorkerPreservesContextErrorsAndQueueOwnership(t *testing.T) {
	target := &routingWorkerTarget{wake: make(chan struct{}, 1)}
	r := &Routing{Queue: target}
	if r.Wakeup() != target.wake {
		t.Fatal("job wakeup not forwarded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if value, err := r.OnMessageContext(ctx, types.Message{}); value != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(value, err)
	}
	target.err = errors.New("controlled routing error")
	if value, err := r.OnMessage(types.Message{}); value != nil || !errors.Is(err, target.err) {
		t.Fatal(value, err)
	}
	r.OnComplete()
	if target.calls != 2 {
		t.Fatal("unexpected queue ownership or delivery", target.calls)
	}
}
