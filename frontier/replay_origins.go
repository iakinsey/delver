package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"

	"github.com/dgraph-io/badger/v3"
)

type ReplayOriginRecord struct {
	ID       uint64    `json:"id"`
	Origin   string    `json:"origin"`
	Site     string    `json:"site"`
	ReadyAt  int64     `json:"ready_at"`
	Pending  [4]uint64 `json:"pending"`
	Failures int       `json:"failures"`
}

// ReplayOrigins preserves the captured origin identities and eligibility clocks.
// Primary URL records alone are not a complete host-readiness fixture.
func (s *Store) ReplayOrigins(ctx context.Context, out io.Writer, match func(string) bool) (int64, error) {
	if match == nil {
		return 0, fmt.Errorf("captured destination policy required")
	}
	var count int64
	encoder := json.NewEncoder(out)
	err := s.view(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.Prefix = []byte("mc/origin/")
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		for it.Seek(options.Prefix); it.ValidForPrefix(options.Prefix); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var origin catalogOrigin
			if err := it.Item().Value(func(raw []byte) error { return json.Unmarshal(raw, &origin) }); err != nil {
				return err
			}
			parsed, err := url.Parse(origin.Origin)
			if err != nil || origin.ID == 0 || origin.Site == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Path != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
				return fmt.Errorf("invalid captured origin metadata")
			}
			if match(origin.Origin) {
				continue
			}
			var failures int
			if err = read(tx, "failures/"+parsed.Host, &failures); err != nil && err != badger.ErrKeyNotFound {
				return err
			}
			if failures < 0 {
				return fmt.Errorf("invalid captured origin failure count")
			}
			if err = encoder.Encode(ReplayOriginRecord{origin.ID, origin.Origin, origin.Site, origin.ReadyAt, origin.Pending, failures}); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}
