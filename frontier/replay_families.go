package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

type ReplayFamilyRecord struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// ReplayFamilies streams the decoded, bounded evidence records through their
// owning store. It exports measurements/fingerprints, never response objects.
func (s *Store) ReplayFamilies(ctx context.Context, out io.Writer, match func(string) bool) (count int64, err error) {
	if match == nil {
		return 0, fmt.Errorf("captured destination policy required")
	}
	encoder := json.NewEncoder(out)
	err = s.view(func(tx *badger.Txn) error {
		for _, prefix := range []string{"trap/family/", "repeated/family/"} {
			opts := badger.DefaultIteratorOptions
			opts.Prefix = []byte(prefix)
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
				if e := ctx.Err(); e != nil {
					it.Close()
					return e
				}
				key := string(it.Item().KeyCopy(nil))
				var raw []byte
				e := it.Item().Value(func(v []byte) error {
					var e error
					raw, e = replayDecodedCopy(key, v)
					return e
				})
				if e == nil && len(raw) > maxFamilyDecoded {
					e = fmt.Errorf("family exceeds existing decoding bound")
				}
				if e == nil {
					_, changed, check := protection.SanitizeJSON(raw, match)
					e = check
					if e == nil && changed {
						e = protection.ErrBlocked
					}
				}
				if e == nil {
					e = encoder.Encode(ReplayFamilyRecord{Key: key, Value: raw})
				}
				if e != nil {
					it.Close()
					return e
				}
				count++
			}
			it.Close()
		}
		return nil
	})
	return
}
