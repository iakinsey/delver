package frontierworker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"time"
)

var errOriginCapacity = errors.New("origin admission capacity unavailable")

type publicationAdmission interface {
	PublicationReady(message.FetcherRequest) (bool, error)
	TryPublication(message.FetcherRequest) (func(), bool, error)
}

func (w *Worker) publishCandidate(ctx context.Context, c frontier.Candidate) (frontier.Candidate, error) {
	if target, ok := w.Output.(publicationAdmission); ok {
		cancel, ready, err := target.TryPublication(c.Request)
		if err != nil {
			return c, err
		}
		if !ready {
			return c, errOriginCapacity
		}
		defer cancel()
	}
	c, err := w.Store.Reserve(ctx, c)
	if err != nil {
		return c, err
	}
	c.Request.QueuedAt = time.Now().UnixNano()
	body, err := json.Marshal(c.Request)
	if err != nil {
		return c, err
	}
	if err = queue.PutContext(ctx, w.Output, types.Message{ID: string(c.Request.RequestID), MessageType: types.FetcherRequestType, Message: body}, 0); err != nil {
		return c, err
	}
	if err = w.Store.Published(c); err != nil {
		return c, err
	}
	return c, nil
}

// Remove unavailable origins in one bounded pass after an admission race.
func (w *Worker) readyPublicationCandidates(ctx context.Context, candidates []frontier.Candidate) ([]frontier.Candidate, int, error) {
	gate, ok := w.Output.(publicationAdmission)
	if !ok {
		return candidates, 0, nil
	}
	kept := candidates[:0]
	deferred := 0
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return kept, deferred, err
		}
		ready, err := gate.PublicationReady(c.Request)
		if err != nil {
			return kept, deferred, err
		}
		if ready {
			kept = append(kept, c)
		} else {
			deferred++
		}
	}
	return kept, deferred, nil
}
