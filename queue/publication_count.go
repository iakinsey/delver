package queue

import (
	"encoding/json"
	"fmt"

	"github.com/dgraph-io/badger/v3"
)

func (s *crawlQueue) publicationCount(tx *badger.Txn) (int64, bool, error) {
	if _, err := tx.Get([]byte("active_ready\x00" + s.params.CrawlID)); err == badger.ErrKeyNotFound {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	var total int64
	for _, state := range []string{"pending", "leased"} {
		item, err := tx.Get([]byte("count\x00" + s.params.CrawlID + "\x00" + state))
		if err != nil {
			return 0, false, err
		}
		var n int64
		if err := item.Value(func(raw []byte) error { return json.Unmarshal(raw, &n) }); err != nil {
			return 0, false, err
		}
		if n < 0 {
			return 0, false, fmt.Errorf("invalid outstanding request count")
		}
		total += n
	}
	return total, true, nil
}
