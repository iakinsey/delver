package frontier

import (
	"errors"
	"time"

	"github.com/dgraph-io/badger/v3"
)

// Most purge chunks contain no affected records. Inspect those bounded chunks
// without taking the frontier writer mutex. A mutation in the read transaction
// returns ErrReadOnlyTxn before changing anything; discard that snapshot and
// repeat the chunk under the normal lock with a fresh synchronous transaction.
// Reset speculative counts and seek positions before repeating it.
func (s *Store) purgeChunk(scan func(*badger.Txn) error, reset func()) error {
	start := time.Now()
	err := s.db.View(scan)
	if !errors.Is(err, badger.ErrReadOnlyTxn) {
		s.measure(start, err)
		return err
	}
	// Encountering a matching record is normal control flow, not a storage
	// failure. Count the read and the following update as separate operations.
	s.measure(start, nil)
	reset()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(scan)
}
