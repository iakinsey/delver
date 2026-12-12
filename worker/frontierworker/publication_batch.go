package frontierworker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/util"
	"time"
)

type reservationBatcher interface {
	ReserveBatch(context.Context, []frontier.Candidate) ([]frontier.Candidate, error)
	PublishedBatch(context.Context, []frontier.Candidate) (int, error)
}
type publicationBatchQueue interface {
	PutBatchContext(context.Context, []types.Message, int) ([]queue.EnqueueResult, error)
}
type publicationResult struct {
	remaining, published, rejected, cooling, hostDeferred int
	reason                                                string
}
type publicationDeferred struct {
	position int
	cause    error
}

func (e *publicationDeferred) Error() string { return e.cause.Error() }
func (e *publicationDeferred) Unwrap() error { return e.cause }

type publicationChoice struct {
	candidate frontier.Candidate
	position  int
	cancel    func()
}

func (w *Worker) publicationTiming(name string, start time.Time) {
	if w.Flow != nil {
		w.Flow.Measure(name, time.Since(start))
	}
}

func (w *Worker) publishBatches(ctx context.Context, storage reservationBatcher, output publicationBatchQueue, candidates []frontier.Candidate, remaining int, scores map[string]float64, selectionTime ...*time.Duration) (publicationResult, error) {
	r := publicationResult{remaining: remaining}
	var selecting time.Time
	var selectedFor time.Duration
	stopSelection := func() {
		if !selecting.IsZero() {
			selectedFor += time.Since(selecting)
			selecting = time.Time{}
		}
	}
	startSelection := func() { stopSelection(); selecting = time.Now() }
	defer func() {
		stopSelection()
		if len(selectionTime) > 0 && selectionTime[0] != nil {
			*selectionTime[0] += selectedFor
		}
	}()
	for len(candidates) > 0 && r.remaining > 0 {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		startSelection()
		choices := []publicationChoice{}
		hosts := map[string]bool{}
		step, repeated, last := w.step, w.repeatedStep, w.lastHost
		for len(candidates) > 0 && len(choices) < min(128, r.remaining, w.BatchSize) {
			at, err := w.selectCandidate(candidates, last, step, repeated, scores)
			if err != nil {
				for _, c := range choices {
					c.cancel()
				}
				return r, err
			}
			c := candidates[at]
			// Flush before revisiting an origin. This retains ordinary pacing
			// decisions and scheduling turns instead of preselecting past a
			// reservation that might reject the next same-origin request.
			if hosts[c.Request.Host] {
				break
			}
			cancel := func() {}
			if gate, ok := w.Output.(publicationAdmission); ok {
				var ready bool
				cancel, ready, err = gate.TryPublication(c.Request)
				if err != nil {
					for _, c := range choices {
						c.cancel()
					}
					return r, err
				}
				if !ready {
					if len(choices) > 0 {
						break
					}
					candidates = append(candidates[:at], candidates[at+1:]...)
					r.hostDeferred++
					r.rejected++
					r.reason = "host admission capacity"
					var skipped int
					candidates, skipped, err = w.readyPublicationCandidates(ctx, candidates)
					r.hostDeferred += skipped
					r.rejected += skipped
					if err != nil {
						return r, err
					}
					continue
				}
			}
			choices = append(choices, publicationChoice{candidate: c, position: at, cancel: cancel})
			candidates = append(candidates[:at], candidates[at+1:]...)
			hosts[c.Request.Host] = true
			step++
			if c.Request.Attempt == 0 {
				repeated++
			}
			last = util.SiteKey(c.Request.Host)
		}
		if len(choices) == 0 {
			break
		}
		rows := make([]frontier.Candidate, len(choices))
		for i, c := range choices {
			rows[i] = c.candidate
		}
		stopSelection()
		start := time.Now()
		reserved, reserveErr := storage.ReserveBatch(ctx, rows)
		w.publicationTiming("publication_reservation", start)
		startSelection()
		if len(reserved) > len(choices) {
			for _, c := range choices {
				c.cancel()
			}
			return r, errors.New("reservation batch returned invalid prefix")
		}
		ordinaryRejection := errors.Is(reserveErr, frontier.ErrCooling) || errors.Is(reserveErr, frontier.ErrTrapExcluded) || errors.Is(reserveErr, frontier.ErrDispatchBudget) || errors.Is(reserveErr, frontier.ErrStaleCandidate)
		// Restore unprocessed suffix rows in exactly their original relative
		// order. Restore even the rejection temporarily: its position anchors
		// any later queue-prefix restoration. It is filtered before selection
		// continues. No full candidate-window copy is needed.
		for i := len(choices) - 1; i >= len(reserved); i-- {
			choices[i].cancel()
			at := choices[i].position
			candidates = append(candidates, frontier.Candidate{})
			copy(candidates[at+1:], candidates[at:])
			candidates[at] = choices[i].candidate
		}
		stopSelection()
		queueErr := w.flushPublication(ctx, storage, output, reserved, &r)
		startSelection()
		for i := 0; i < len(reserved); i++ {
			choices[i].cancel()
		}
		var deferred *publicationDeferred
		if errors.As(queueErr, &deferred) {
			// Selection after an unfinished older generation uses the actual
			// committed turn, not the tentative turn for the deferred input.
			for i := len(reserved) - 1; i > deferred.position; i-- {
				at := choices[i].position
				c := reserved[i]
				c.State = choices[i].candidate.State
				candidates = append(candidates, frontier.Candidate{})
				copy(candidates[at+1:], candidates[at:])
				candidates[at] = c
			}
			r.rejected++
			r.reason = "previous queue generation pending"
			queueErr = nil
		}
		if queueErr != nil {
			return r, errors.Join(queueErr, reserveErr)
		}
		if ordinaryRejection && len(reserved) < len(choices) {
			uri := choices[len(reserved)].candidate.Request.URI
			for i, c := range candidates {
				if c.Request.URI == uri {
					candidates = append(candidates[:i], candidates[i+1:]...)
					break
				}
			}
		}
		if reserveErr == nil {
			continue
		}
		if !ordinaryRejection {
			return r, reserveErr
		}
		r.rejected++
		switch {
		case errors.Is(reserveErr, frontier.ErrStaleCandidate):
			r.reason = "candidate changed"
			if w.Flow != nil {
				w.Flow.Counter("selection_stale", 1)
			}
		case errors.Is(reserveErr, frontier.ErrCooling):
			r.cooling++
			r.reason = "host cooldown"
		case errors.Is(reserveErr, frontier.ErrDispatchBudget):
			r.reason = "request budget reached"
			r.remaining = 0
			return r, nil
		case errors.Is(reserveErr, frontier.ErrTrapExcluded):
			if target, ok := w.Store.(interface {
				ParkTraps(context.Context, []frontier.Candidate) error
			}); ok {
				if err := target.ParkTraps(ctx, []frontier.Candidate{choices[len(reserved)].candidate}); err != nil {
					return r, err
				}
			}
		}
	}
	return r, nil
}

func (w *Worker) flushPublication(ctx context.Context, storage reservationBatcher, output publicationBatchQueue, rows []frontier.Candidate, r *publicationResult) error {
	if len(rows) == 0 {
		return nil
	}
	messages := make([]types.Message, len(rows))
	for i := range rows {
		rows[i].Request.QueuedAt = time.Now().UnixNano()
		body, err := json.Marshal(rows[i].Request)
		if err != nil {
			return err
		}
		messages[i] = types.Message{ID: string(rows[i].Request.RequestID), MessageType: types.FetcherRequestType, Message: body}
	}
	start := time.Now()
	results, enqueueErr := output.PutBatchContext(ctx, messages, 0)
	w.publicationTiming("publication_enqueue", start)
	if len(results) > len(rows) {
		return errors.New("queue batch returned invalid prefix")
	}
	ack := make([]frontier.Candidate, 0, len(results))
	for i, result := range results {
		if result.Committed {
			ack = append(ack, rows[i])
		} else if result.Suppressed {
			r.rejected++
		} else {
			return errors.New("queue batch returned unconfirmed input")
		}
	}
	// Suppressed inputs deliberately keep their recovery reservation. If a
	// block is subsequently removed they can be replayed; acknowledging an
	// input that never reached the queue could otherwise strand it.
	start = time.Now()
	done, ackErr := storage.PublishedBatch(ctx, ack)
	w.publicationTiming("publication_acknowledgment", start)
	if done < 0 || done > len(ack) {
		return errors.New("acknowledgment batch returned invalid prefix")
	}
	for _, c := range ack[:done] {
		w.lastHost = util.SiteKey(c.Request.Host)
		if w.Strategy == "adaptive" && w.step%5 == 4 {
			w.metrics.IncrCounter([]string{"frontier", "exploration"}, 1)
		}
		if c.Discovered > 0 {
			w.metrics.AddSample([]string{"frontier", "scheduling_latency_ms"}, float32(time.Since(time.Unix(0, c.Discovered)).Milliseconds()))
		}
		w.metrics.IncrCounter([]string{"frontier", "published"}, 1)
		w.step++
		if c.Request.Attempt == 0 {
			w.repeatedStep++
		}
		r.published++
		r.remaining--
		r.reason = "requests published"
	}
	if ackErr == nil && done != len(ack) {
		return errors.New("acknowledgment batch returned incomplete prefix without error")
	}
	var deferred *queue.GenerationPendingError
	if ackErr == nil && errors.As(enqueueErr, &deferred) {
		if deferred.Index != len(results) || deferred.Index >= len(rows) {
			return errors.New("queue returned invalid deferred position")
		}
		return &publicationDeferred{position: deferred.Index, cause: enqueueErr}
	}
	if enqueueErr != nil {
		return errors.Join(enqueueErr, ackErr)
	}
	return ackErr
}
