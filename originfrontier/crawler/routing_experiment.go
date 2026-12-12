package crawler

import (
	"context"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/types"
	"time"
)

type routingTarget interface {
	RouteDiscoveries(context.Context) (uint64, error)
	RoutingWakeup() <-chan struct{}
}

// Routing is an ordinary job worker servicing one native destination per turn.
type Routing struct {
	Queue      routingTarget
	controller *flow.Controller
}

func (r *Routing) OnMessage(m types.Message) (interface{}, error) {
	return r.OnMessageContext(context.Background(), m)
}
func (r *Routing) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	at := time.Now()
	defer func() {
		if r.controller != nil {
			r.controller.Measure("frontier_maintenance_pass", time.Since(at))
		}
	}()
	_, err := r.Queue.RouteDiscoveries(ctx)
	return nil, err
}
func (r *Routing) OnComplete()                               {}
func (r *Routing) Wakeup() <-chan struct{}                   { return r.Queue.RoutingWakeup() }
func (r *Routing) SetFlow(c *flow.Controller, _ flow.Policy) { r.controller = c }
