package crawler

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/flow"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/worker"
)

// Projection uses the existing job manager, timer queue and worker contracts.
// It drains one bounded native report prefix; the queue owns its durable state.
type Projection struct {
	Queue      *next.PagedQueue
	BulkPoll   bool
	bulkWake   chan struct{}
	controller *flow.Controller
	turn       atomic.Uint64
}

var _ worker.Worker = (*Projection)(nil)
var _ worker.ContextWorker = (*Projection)(nil)

func (p *Projection) OnMessage(m types.Message) (interface{}, error) {
	return p.OnMessageContext(context.Background(), m)
}
func (p *Projection) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	defer func() {
		if p.Queue.LifecycleMaintenancePending() {
			if p.BulkPoll {
				select {
				case p.bulkWake <- struct{}{}:
				default:
				}
			} else {
				p.Queue.WakeLifecycleMaintenance()
			}
		}
	}()
	started := time.Now()
	defer func() {
		if p.controller != nil {
			// Includes detector turns, errors, owner waits and durable commits.
			// The report-only timer below remains a separate attribution.
			p.controller.Measure("frontier_maintenance_pass", time.Since(started))
		}
	}()
	turn := p.turn.Add(1)
	if turn%6 == 0 || p.Queue.PeriodicRevisitsEnabled() {
		worked, err := p.Queue.ProcessLifecycleMaintenance(ctx)
		if err != nil {
			return nil, err
		}
		// Periodic visits must not starve report projection at short revisit
		// intervals. The ordinary reserved lifecycle turn remains bounded.
		if worked && turn%6 == 0 {
			return nil, nil
		}
	}
	if turn%16 == 0 {
		at := time.Now()
		err := p.Queue.CheckpointReports(ctx)
		if p.controller != nil {
			p.controller.Measure("frontier_sql_checkpoint", time.Since(at))
		}
		return nil, err
	}
	if turn%3 == 0 {
		worked, err := p.Queue.ProcessTrapMaintenance(ctx)
		if err != nil {
			return nil, err
		}
		if worked {
			if p.BulkPoll {
				select {
				case p.bulkWake <- struct{}{}:
				default:
				}
			}
			return nil, nil
		}
	}
	if turn%3 == 2 {
		worked, err := p.Queue.ProcessRepeatedMaintenance(ctx)
		if err != nil {
			return nil, err
		}
		if worked {
			if p.BulkPoll {
				select {
				case p.bulkWake <- struct{}{}:
				default:
				}
			}
			return nil, nil
		}
	}
	at := time.Now()
	var e error
	if p.BulkPoll {
		var full bool
		_, full, e = p.Queue.ProjectReportsBulk(ctx)
		if e == nil && full {
			select {
			case p.bulkWake <- struct{}{}:
			default:
			}
		}
	} else {
		_, e = p.Queue.ProjectReports(ctx)
	}
	if p.controller != nil {
		p.controller.Measure("frontier_report_projection", time.Since(at))
	}

	return nil, e
}
func (p *Projection) OnComplete() {}
func (p *Projection) Wakeup() <-chan struct{} {
	if p.BulkPoll {
		return p.bulkWake
	}
	return p.Queue.ReportWakeup()
}
func (p *Projection) SetFlow(c *flow.Controller, _ flow.Policy) { p.controller = c }
