package originfrontier

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

type visitHintObservation struct {
	queued     time.Time
	controller *flow.Controller
}

// RememberVisits warms only the bounded duplicate hint. It neither creates a
// request nor changes exact pending deliveries. Source callbacks are bounded.
func (q *ReadyQueue) RememberVisits(ctx context.Context, uris []string) error {
	groups, refs, err := q.visitHintGroups(uris)
	if err != nil {
		return err
	}
	err = q.options.Policy.GuardMany(refs, func() error {
		for i, group := range groups {
			if len(group) == 0 {
				continue
			}
			if a := q.owners[i].call(ctx, readyCommand{kind: "remember_visits", puts: group}); a.err != nil {
				return a.err
			}
		}
		return nil
	})
	if errors.Is(err, protection.ErrBlocked) || errors.Is(err, protection.ErrChanged) {
		return nil
	}
	return err
}

// Warming the advisory RAM hint is never a prerequisite for a decision already
// established by the exact durable history. A busy mailbox omits only the hint;
// later discoveries still consult authoritative history. No delivery is lost.
func (q *ReadyQueue) warmHistoricalVisits(ctx context.Context, uris []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	groups, _, err := q.visitHintGroups(uris)
	if err != nil {
		return err
	}
	for i, group := range groups {
		if len(group) == 0 {
			continue
		}
		cmd := readyCommand{kind: "warm_visits", puts: group, reply: make(chan readyAnswer, 1)}
		if c := q.controller.Load(); c != nil {
			cmd.hintObservation = &visitHintObservation{queued: time.Now(), controller: c}
		}
		queued := false
		select {
		case <-q.owners[i].done:
		case q.owners[i].commands <- cmd:
			queued = true
		default:
		}
		if c := q.controller.Load(); c != nil {
			if queued {
				c.Counter("frontier_history_hint_queued", int64(len(group)))
			} else {
				c.Counter("frontier_history_hint_skipped", int64(len(group)))
			}
		}
	}
	return nil
}

func (q *ReadyQueue) visitHintGroups(uris []string) ([][]readyCommand, []string, error) {
	if len(uris) > 128 {
		return nil, nil, errors.New("visit bootstrap batch exceeds 128 records")
	}
	groups := make([][]readyCommand, len(q.owners))
	refs := []string{}
	for _, uri := range uris {
		u, err := url.Parse(uri)
		if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, nil, errors.New("invalid historical visit location")
		}
		if err = q.options.Policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		key := site.Key(uri)
		owner := q.ownerIndex(key)
		groups[owner] = append(groups[owner], readyCommand{work: Work{URL: uri, Site: key}})
		refs = append(refs, uri)
	}
	return groups, refs, nil
}
