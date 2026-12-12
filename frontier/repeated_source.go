package frontier

import (
	"context"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

// ReadRepeatedSource reads a bounded immutable prefix for a receiver-owned
// checkpoint. It neither acknowledges nor deletes source records. Purged gaps
// count against the bound and advance through, including an entirely empty page.
// The receiver commits rows and through together before retirement is requested.
func (s *Store) ReadRepeatedSource(ctx context.Context, after int64, limit int) ([]repetition.Update, int64, error) {
	if after < 0 || limit < 1 || limit > 128 {
		return nil, after, errors.New("bounded repeated source read required")
	}
	updates := make([]repetition.Update, 0, limit)
	through := after
	err := s.boundedReadView(func(tx *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var revision int64
		if err := repeatedRead(tx, "repeated/revision", &revision); err != nil {
			return err
		}
		if after > revision {
			return errors.New("repeated receiver checkpoint exceeds source revision")
		}
		if after == revision {
			return nil
		}
		// Avoid overflowing after+limit for invalid future cursors.
		through = after + min(int64(limit), revision-after)
		for offset := int64(1); offset <= through-after; offset++ {
			next := after + offset
			if err := ctx.Err(); err != nil {
				return err
			}
			var u repetition.Update
			if err := read(tx, fmt.Sprintf("repeated/projection/%020d", next), &u); errors.Is(err, badger.ErrKeyNotFound) {
				continue
			} else if err != nil {
				return err
			}
			if u.Revision != next {
				return errors.New("repeated source revision mismatch")
			}
			updates = append(updates, u)
		}
		return nil
	})
	if err != nil {
		return nil, after, err
	}
	return updates, through, nil
}
