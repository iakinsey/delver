package frontiercodec

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
)

// RecoverIsolatedDeliveries is exclusive clone preparation, never production
// startup recovery. The isolated application factory requires proof that no
// request queues were copied. Uncopied response objects must not be read; the
// original URL/sequence/traversal is replayed as a fresh isolated delivery.
func (s *ResidentFrontier) RecoverIsolatedDeliveries(ctx context.Context, uris []string) (int, error) {
	if len(uris) > 128 {
		return 0, errorsLimit
	}
	groups := make([][]ResidentChange, len(s.actors))
	rows := make([][]frontier.Candidate, len(s.actors))
	seen := map[string]bool{}
	for _, uri := range uris {
		if seen[uri] {
			continue
		}
		seen[uri] = true
		owner, actor, err := s.owner(uri)
		if err != nil {
			return 0, err
		}
		current, err := actor.CurrentRequest(ctx, uri)
		if errors.Is(err, ErrReadChanged) {
			return 0, err
		}
		if err != nil {
			return 0, err
		}
		c := current.Record.Candidate
		if c.State != "dispatched" && c.State != "reserved" {
			continue
		}
		c.State = "pending"
		c.Request.RequestID = types.NewV4()
		c.Request.FrontierGeneration = types.NewV4()
		c.Request.QueuedAt = 0
		current.Record.Candidate = c
		row, err := CandidatePending(current.Record)
		if err != nil {
			return 0, err
		}
		groups[owner.Shard] = append(groups[owner.Shard], ResidentChange{Row: row, State: "pending", ExpectedRevision: &current.Revision})
		rows[owner.Shard] = append(rows[owner.Shard], c)
	}
	done := 0
	for shard, changes := range groups {
		for len(changes) > 0 {
			count := min(residentMaxChange, len(changes))
			part := changes[:count]
			candidates := rows[shard][:count]
			if _, err := s.actors[shard].ApplyRevision(ctx, residentOperation("isolated-unowned-delivery", candidates), part); err != nil {
				return done, err
			}
			done += count
			changes = changes[count:]
			rows[shard] = rows[shard][count:]
		}
	}
	return done, nil
}
