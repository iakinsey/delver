package queue

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

// EnqueueResult describes a processed input. Suppressed inputs never became
// queue records; duplicate delivery identities are successful idempotent writes.
type EnqueueResult struct{ Committed, Suppressed bool }

// ErrGenerationPending leaves the newer reservation recoverable until the
// existing queue generation completes. It must not block unrelated work.
var ErrGenerationPending = errors.New("previous frontier generation is still")

// GenerationPendingError identifies the first unconfirmed input after a
// committed prefix. Its reservation must remain replayable while the older
// queue delivery finishes; unrelated inputs may be selected again immediately.
type GenerationPendingError struct {
	Index int
	Err   error
}

func (e *GenerationPendingError) Error() string { return e.Err.Error() }
func (e *GenerationPendingError) Unwrap() error { return e.Err }

// PutBatchContext returns a confirmed processed prefix. It does not weaken the
// queue's synchronous commits or couple its database to frontier transactions.
func (s *crawlQueue) PutBatchContext(ctx context.Context, messages []types.Message, priority int) ([]EnqueueResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-s.done:
		return nil, fmt.Errorf("crawl queue stopped")
	default:
	}
	if len(messages) > 128 {
		return nil, fmt.Errorf("publication batch exceeds 128 records")
	}
	prepared := make([]*types.Message, len(messages))
	for i, msg := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		msg, err = prepareQueuedContent(msg, s.content, s.policy)
		if err != nil {
			return nil, err
		}
		if err = s.policy.CheckPayload(msg.Message); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, err
		}
		clean, err := s.policy.SanitizePayload(msg.Message)
		if err != nil {
			return nil, err
		}
		if clean == nil && len(msg.Message) > 0 {
			continue
		}
		msg.Message = clean
		msg, err = s.normalizeMessage(msg)
		if err != nil {
			return nil, err
		}
		prepared[i] = &msg
	}
	var out []EnqueueResult
	size := len(messages)
	changed := 0
	for len(out) < len(messages) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		n := min(size, len(messages)-len(out))
		offset := len(out)
		var labels []string
		for _, msg := range prepared[offset : offset+n] {
			if msg != nil {
				labels = append(labels, protection.PayloadURLs(msg.Message)...)
			}
		}
		var pending []EnqueueResult
		var deferred error
		err := s.policy.GuardMany(labels, func() error {
			return s.updateCount(ctx, n, func(tx *badger.Txn) error {
				pending = nil
				deferred = nil
				for _, msg := range prepared[offset : offset+n] {
					if err := ctx.Err(); err != nil {
						return err
					}
					if msg == nil {
						pending = append(pending, EnqueueResult{Suppressed: true})
						continue
					}
					if err := s.putRecord(tx, *msg); err != nil {
						if errors.Is(err, ErrGenerationPending) {
							deferred = err
							return nil
						}
						return err
					}
					pending = append(pending, EnqueueResult{Committed: true})
				}
				return nil
			})
		})
		if errors.Is(err, badger.ErrTxnTooBig) && n > 1 {
			size = n / 2
			continue
		}
		if errors.Is(err, protection.ErrBlocked) && changed < 16 {
			changed++
			for i, msg := range prepared[offset : offset+n] {
				if msg != nil && errors.Is(s.policy.CheckPayload(msg.Message), protection.ErrBlocked) {
					prepared[offset+i] = nil
				}
			}
			continue
		}
		if err != nil {
			return out, err
		}
		out = append(out, pending...)
		if deferred != nil {
			return out, &GenerationPendingError{Index: len(out), Err: deferred}
		}
	}
	return out, nil
}
