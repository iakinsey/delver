package originfrontier

import (
	"context"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// A retired store is no longer an authority for the SQL ledger. Its cleanup
// still synchronously updates local exact counts and receipts; it must not
// subtract those same URLs from the active legacy/native report a second time.
// Only the ownership-marker-checked archive constructor invokes this method.
func (s *SpineStore) detachArchiveProjection(ctx context.Context) error {
	if s.accountingProjection.Load() != nil {
		return errors.New("active report owner cannot become an archive")
	}
	return s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		key := []byte("native-url/projected")
		mode, e := s.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		if len(mode) > 0 && mode[0] == 2 {
			return errors.New("accounting migration must finish before retirement")
		}
		if len(mode) == 0 {
			return errSpineAlreadyCommitted
		}
		return preparedURLSet(v, b, key, nil)
	}}).err
}
