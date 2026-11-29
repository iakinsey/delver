package frontier

import (
	"context"
	"github.com/iakinsey/delver/resource/badgerstore"
)

// CompactCopy exports the exact latest logical state, excluding superseded
// physical versions. It never replaces or unlocks the owning database.
func (s *Store) CompactCopy(ctx context.Context, destination string) (string, string, error) {
	return badgerstore.CompactCopy(ctx, s.db, destination)
}
