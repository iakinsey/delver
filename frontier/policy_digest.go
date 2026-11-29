package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"strings"
	"time"
)

// AnalysisDigest compares complete deterministic detector state. Only the wall
// clock when a trap decision was recorded is excluded; its evidence, settings,
// routing, memberships and all observation identities remain in the digest.
func (s *Store) AnalysisDigest(ctx context.Context) (string, int64, error) {
	digest := sha256.New()
	var keys int64
	e := s.view(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		for _, prefix := range []string{"repeated/", "trap/"} {
			for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				item := it.Item()
				key := string(item.Key())
				if e := item.Value(func(value []byte) error {
					raw, e := decodeStored(key, value)
					if e != nil {
						return e
					}
					if strings.HasPrefix(key, "trap/blocked/") {
						var decision TrapDecision
						if e = json.Unmarshal(raw, &decision); e != nil {
							return e
						}
						decision.At = time.Time{}
						raw, e = json.Marshal(decision)
						if e != nil {
							return e
						}
					}
					digestPart(digest, []byte(key))
					digestPart(digest, raw)
					keys++
					return nil
				}); e != nil {
					return e
				}
			}
		}
		return nil
	})
	return fmt.Sprintf("%x", digest.Sum(nil)), keys, e
}
