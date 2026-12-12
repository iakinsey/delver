package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

// Due work comes from the owner's deadline heap, never retained URL history.
func (s *ResidentFrontier) DrainRetries(ctx context.Context, limit int) error {
	if limit < 1 {
		return errorsLimit
	}
	limit = min(128, limit)
	if err := s.healthError(); err != nil {
		return err
	}
	first := int(s.next.Add(1)-1) % len(s.actors)
	remaining := limit
	for turn := range s.actors {
		if remaining == 0 {
			break
		}
		shard := (first + turn) % len(s.actors)
		actor := s.actors[shard]
		heads, err := actor.Recovery(ctx, "retry", s.now().UnixNano(), remaining)
		if err != nil {
			return err
		}
		for _, head := range heads {
			remaining--
			current, err := actor.Current(ctx, head.ID)
			if errors.Is(err, ErrReadChanged) || errors.Is(err, ErrNotFound) || errors.Is(err, protection.ErrBlocked) {
				continue
			}
			if err != nil {
				return err
			}
			c := current.Record.Candidate
			if c.State != "retry_wait" || c.NextAttempt > s.now().UnixNano() {
				continue
			}
			c.State = "pending"
			c.NextAttempt = 0
			c.Request.Attempt++
			c.Request.RequestID = types.NewV4()
			c.Request.FrontierGeneration = types.NewV4()
			current.Record.Candidate = c
			row, err := CandidatePending(current.Record)
			if err != nil {
				return err
			}
			_, err = actor.ApplyRevision(ctx, fmt.Sprintf("retry/%d/%d/%s", current.Record.ID, current.Revision, c.Request.RequestID), []ResidentChange{{Row: row, State: "pending", ExpectedRevision: &current.Revision}})
			if errors.Is(err, ErrReadChanged) || errors.Is(err, protection.ErrBlocked) {
				continue
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *ResidentFrontier) Cleanup(ctx context.Context, _ time.Time) (int, error) {
	// Constructor rejects finite expiration/recrawl until migration is available.
	// Physical journal retirement is separately gated on complete checkpoints.
	return 0, s.DrainRetries(ctx, s.params.Retention.CleanupBatchSize)
}
