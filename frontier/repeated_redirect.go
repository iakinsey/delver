package frontier

import (
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

// A forwarded delivery is not content evidence for its requesting host. Retain
// its delivery identity for replay and clear stale routing of the source URL,
// without borrowing the target's family or changing either site's observations.
func (s *Store) recordRepeatedForward(tx *badger.Txn, p repetition.Profile, live bool, epoch int64) error {
	return s.evidenceAnalyzer().RecordRepeatedForward(s.detectorTransaction(tx), p, live, epoch)
}
