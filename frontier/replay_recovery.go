package frontier

import (
	"context"
	"fmt"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types"
)

// RebindReplayDelivery is used only by the offline clone-recovery tool after
// the unchanged queue's Recover operation creates a fresh request identity.
// Traversal, generation, state, counters and ownership are otherwise preserved.
func (s *Store) RebindReplayDelivery(ctx context.Context, uri string, expected, generation, replacement types.UUID) error {
	if expected == "" || generation == "" || replacement == "" {
		return fmt.Errorf("complete replay identity required")
	}
	return s.policy.GuardMany([]string{uri}, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.update(func(tx *badger.Txn) error {
			var c Candidate
			if err := s.readCandidate(tx, uri, &c); err != nil {
				return err
			}
			if c.State != "dispatched" || c.Terminal != 0 || c.Request.FrontierGeneration != generation || (c.Request.RequestID != expected && c.Request.RequestID != replacement) {
				return fmt.Errorf("replay delivery identity changed")
			}
			if c.Request.RequestID == replacement {
				return nil
			}
			c.Request.RequestID = replacement
			return s.writeCandidate(tx, c)
		})
	})
}
