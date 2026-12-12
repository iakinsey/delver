package crawler

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/iakinsey/delver/flow"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type Publisher struct {
	Service           *Service
	Output            queue.Queue
	Strategy          next.Strategy
	LocalLimit, Batch int
	controller        *flow.Controller
	lastSite          string
	step              uint64
}

func (p *Publisher) OnComplete() {}
func (p *Publisher) SetFlow(c *flow.Controller, policy flow.Policy) {
	p.controller = c
	p.Batch = policy.RefillBatch
}
func (p *Publisher) OnMessage(m types.Message) (interface{}, error) {
	return p.OnMessageContext(context.Background(), m)
}
func (p *Publisher) Wakeup() <-chan struct{} {
	if q, ok := p.Output.(interface{ PublicationChanges() <-chan struct{} }); ok {
		return q.PublicationChanges()
	}
	return nil
}
func (p *Publisher) OnMessageContext(ctx context.Context, _ types.Message) (interface{}, error) {
	started := time.Now()
	selection := time.Duration(0)
	defer func() {
		if p.controller != nil && selection > 0 {
			p.controller.Measure("publisher_selection", selection)
		}
	}()
	usable, raw := p.Output.Len(), p.Output.Len()
	if q, ok := p.Output.(interface{ PublicationState() (int64, int64, error) }); ok {
		var err error
		usable, raw, err = q.PublicationState()
		if err != nil {
			return nil, err
		}
	}
	remaining := p.Batch - int(usable)
	reason := "requests published"
	if p.controller != nil {
		remaining, _, _, reason = p.controller.DispatchQueueBounds(int(usable), int(raw))
	}
	if remaining <= 0 {
		if p.controller != nil {
			p.controller.ReportDispatch(0, 0, 0, 0, false, reason)
		}
		return nil, nil
	}
	remaining = min(128, remaining)
	if p.Batch > 0 {
		remaining = min(remaining, p.Batch)
	}
	// Include capacity preparation in real selection passes; a slow queue
	// occupancy read must not disappear outside the selection measurement.
	selection = time.Since(started)
	availability := next.Availability{DefaultCredit: max(1, p.LocalLimit), Overrides: map[string]int{}}
	processed, deferred, inspected := 0, 0, 0
	// Only origins rejected by the queue enter this bounded refill's override
	// set. No callback, queue lock or storage access runs on a scheduling owner.
	for pass := 0; pass < 16 && remaining > 0; pass++ {
		begin := time.Now()
		choices, err := p.Service.Plan(ctx, p.Strategy, remaining, availability)
		if err != nil {
			selection += time.Since(begin)
			return nil, err
		}
		inspected += len(choices)
		var selected []Choice
		var messages []types.Message
		var releases []func()
		// Every exit path must return queue admission credits, including policy
		// failures after earlier candidates acquired them. Clear after returning
		// them normally so deferred cleanup cannot release a credit twice.
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		for len(choices) > 0 && len(selected) < remaining {
			at := p.pick(choices)
			choice := choices[at]
			choices = append(choices[:at], choices[at+1:]...)
			if err = ctx.Err(); err != nil {
				for _, release := range releases {
					release()
				}
				releases = nil
				return nil, err
			}
			if err = p.Service.policy.Check(choice.Work.URL); errors.Is(err, protection.ErrBlocked) {
				if err = p.Service.Consume(ctx, []Choice{choice}, false); err != nil {
					return nil, err
				}
				continue
			} else if err != nil {
				return nil, err
			}
			request := message.FetcherRequest{URI: choice.Work.URL, Origin: choice.Work.Source, ScopeRoot: choice.Work.Scope, Depth: choice.Work.Depth, Hops: choice.Work.Hops}
			if gate, ok := p.Output.(interface {
				TryPublication(message.FetcherRequest) (func(), bool, error)
			}); ok {
				release, ready, e := gate.TryPublication(request)
				if e != nil {
					for _, r := range releases {
						r()
					}
					releases = nil
					return nil, e
				}
				if !ready {
					availability.Overrides[choice.Work.Origin] = 0
					deferred++
					continue
				}
				releases = append(releases, release)
			}
			msg, e := types.NewMessage(request, types.FetcherRequestType)
			if e != nil {
				for _, r := range releases {
					r()
				}
				releases = nil
				return nil, e
			}
			selected = append(selected, choice)
			messages = append(messages, msg)
		}
		selection += time.Since(begin)
		if len(messages) == 0 {
			if len(choices) == 0 && deferred == 0 {
				break
			}
			continue
		}
		enqueue := time.Now()
		var results []queue.EnqueueResult
		if batch, ok := p.Output.(interface {
			PutBatchContext(context.Context, []types.Message, int) ([]queue.EnqueueResult, error)
		}); ok {
			results, err = batch.PutBatchContext(ctx, messages, 0)
		} else {
			for _, msg := range messages {
				if err = queue.PutContext(ctx, p.Output, msg, 0); err != nil {
					break
				}
				results = append(results, queue.EnqueueResult{Committed: true})
			}
		}
		if p.controller != nil {
			p.controller.Measure("publication_enqueue", time.Since(enqueue))
		}
		for _, release := range releases {
			release()
		}
		releases = nil
		var accepted, suppressed []Choice
		for i, result := range results {
			if i >= len(selected) {
				return nil, errors.New("queue returned too many enqueue results")
			}
			if result.Committed {
				accepted = append(accepted, selected[i])
			} else if result.Suppressed {
				suppressed = append(suppressed, selected[i])
			}
		}
		consume := time.Now()
		if e := p.Service.Consume(ctx, accepted, true); e != nil {
			return nil, e
		}
		if e := p.Service.Consume(ctx, suppressed, false); e != nil {
			return nil, e
		}
		if p.controller != nil {
			p.controller.Measure("frontier_consume", time.Since(consume))
		}
		n := len(accepted) + len(suppressed)
		processed += len(accepted)
		remaining -= n
		if err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	if p.controller != nil {
		p.controller.ReportDispatch(inspected, 0, processed, processed, true, reason)
		p.controller.ReportHostDeferred(deferred)
		p.controller.Measure("publisher_total", time.Since(started))
	}
	return nil, nil
}
func (p *Publisher) pick(choices []Choice) int {
	// Traversal is defined over eligible pending work, with canonical-site turns
	// breaking equal-depth ties. Physical partition order is not traversal order.
	eligible := make([]int, 0, len(choices))
	depth := choices[0].Work.Depth
	if p.Strategy == next.BreadthFirst || p.Strategy == next.DepthFirst {
		for _, c := range choices {
			if p.Strategy == next.BreadthFirst && c.Work.Depth < depth || p.Strategy == next.DepthFirst && c.Work.Depth > depth {
				depth = c.Work.Depth
			}
		}
	}
	for i, c := range choices {
		if p.Strategy == next.BreadthFirst || p.Strategy == next.DepthFirst {
			if c.Work.Depth != depth {
				continue
			}
		}
		eligible = append(eligible, i)
	}
	// Adaptive's within-owner candidate order already reflects recent yields.
	// Cross-owner weighted merging is not complete in this RAM diagnostic.
	if p.Strategy == next.Adaptive && p.step%5 != 4 {
		p.step++
		at := eligible[0]
		p.lastSite = choices[at].Work.Site
		return at
	}
	sites := map[string]bool{}
	for _, i := range eligible {
		sites[choices[i].Work.Site] = true
	}
	names := make([]string, 0, len(sites))
	for name := range sites {
		names = append(names, name)
	}
	sort.Strings(names)
	chosen := names[0]
	for _, name := range names {
		if name > p.lastSite {
			chosen = name
			break
		}
	}
	at := eligible[0]
	for _, i := range eligible {
		if choices[i].Work.Site == chosen {
			at = i
			break
		}
	}
	p.lastSite = chosen
	p.step++
	return at
}
