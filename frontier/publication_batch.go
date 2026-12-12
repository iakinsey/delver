package frontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

// ReserveBatch returns only the committed prefix. A normal admission rejection
// ends that prefix without changing the rejected row or later rows. Oversized
// transactions roll back before retrying a smaller chunk.
func (s *Store) ReserveBatch(ctx context.Context, rows []Candidate) ([]Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(rows) > 128 {
		return nil, fmt.Errorf("publication batch exceeds 128 records")
	}
	var out []Candidate
	var stopped error
	labels := make([]string, len(rows))
	for i, c := range rows {
		labels[i] = c.Request.URI
	}
	err := s.policy.GuardMany(labels, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		var pending []Candidate
		_, err := s.updateBoundedAfterCommit(len(rows), func(tx *badger.Txn, n int) (int, error) {
			pending = nil
			stopped = nil
			for i := 0; i < n; i++ {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				c := rows[len(out)+i]
				if err := s.reserveTx(tx, &c); err != nil {
					if errors.Is(err, ErrCooling) || errors.Is(err, ErrTrapExcluded) || errors.Is(err, ErrDispatchBudget) || errors.Is(err, ErrStaleCandidate) {
						stopped = err
						return len(pending), nil
					}
					return 0, err
				}
				pending = append(pending, c)
			}
			return len(pending), nil
		}, func(n int) {
			out = append(out, pending[:n]...)
			if n > 0 {
				s.publicationMetric("reservation_commits", 1)
			}
		})
		return err
	})
	if err != nil {
		return out, err
	}
	return out, stopped
}

// PublishedBatch preserves the existing reservation/queue/ack protocol. Queue
// commits can already be executing; generation and fast-outcome checks are the
// same as the single-row path. No cross-database atomicity is assumed.
func (s *Store) PublishedBatch(ctx context.Context, rows []Candidate) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(rows) > 128 {
		return 0, fmt.Errorf("publication batch exceeds 128 records")
	}
	labels := make([]string, len(rows))
	for i, c := range rows {
		labels[i] = c.Request.URI
	}
	total := 0
	err := s.policy.GuardMany(labels, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		var offset int
		_, err := s.updateBoundedAfterCommit(len(rows), func(tx *badger.Txn, n int) (int, error) {
			for i := 0; i < n; i++ {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				if err := s.publishedTx(tx, rows[offset+i]); err != nil {
					return 0, err
				}
			}
			return n, nil
		}, func(n int) {
			offset += n
			total += n
			if n > 0 {
				s.publicationMetric("acknowledgment_commits", 1)
			}
		})
		return err
	})
	if errors.Is(err, protection.ErrBlocked) {
		// A changed policy must not hold unrelated acknowledgments hostage.
		for total < len(rows) {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			if err := s.Published(rows[total]); err != nil {
				return total, err
			}
			total++
		}
		return total, nil
	}
	return total, err
}
