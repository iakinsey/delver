package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// RecordOutcomeMetadata is the isolated worker adapter's temporary legacy
// metrics/hash owner. The authoritative URL outcome must already be durable.
// Replaying its delivery cannot increment lifetime outcomes or rewards twice.
// This bridge is not a completed sharded hash/family ownership implementation.
func (s *Store) RecordOutcomeMetadata(ctx context.Context, id string, r message.FetcherResponse, host string) error {
	if id == "" {
		return fmt.Errorf("outcome delivery identity required")
	}
	uri, err := Normalize(r.URI, "")
	if err != nil {
		return err
	}
	input, err := json.Marshal(struct {
		Response message.FetcherResponse
		Host     string
	}{r, host})
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(input))
	key := fmt.Sprintf("trap/outcome-receipt/%s/%x", site.Key(uri), sha256.Sum256([]byte(id)))
	return s.policy.GuardMany([]string{r.URI, r.EffectiveURI}, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.update(func(tx *badger.Txn) error {
			var receipt evidenceReceipt
			if err := read(tx, key, &receipt); err == nil {
				if receipt.Digest != digest {
					return fmt.Errorf("outcome metadata replay changed payload")
				}
				return nil
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			if err := s.recordOutcomeMetricsTx(tx, uri, host, r); err != nil {
				return err
			}
			return writeTTL(tx, key, evidenceReceipt{URI: r.URI, EffectiveURI: r.EffectiveURI, Digest: digest, Completed: 1}, time.Duration(s.params.Retention.DedupFor))
		})
	})
}
