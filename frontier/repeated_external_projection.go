package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

// RepeatedProjectionDelivery identifies an immutable resource-owned outbox
// entry. InputDigest covers its original bytes; Update may hydrate current
// family summaries before its first projection. Receipts pin that first result.
// This is an internal optional storage capability, not a worker interface.
type RepeatedProjectionDelivery struct {
	ID          string
	InputDigest string
	Update      repetition.Update
}

// AppendRepeatedProjections reuses the retained report revision owner. All
// waiting deliveries and their receipts share one synchronous transaction; a
// replay after a native acknowledgment failure cannot assign another revision.
func (s *Store) AppendRepeatedProjections(ctx context.Context, deliveries []RepeatedProjectionDelivery) error {
	if len(deliveries) == 0 {
		return ctx.Err()
	}
	if len(deliveries) > 128 {
		return errors.New("projection delivery batch exceeds 128 records")
	}
	refs := []string{}
	for _, delivery := range deliveries {
		digest, err := hex.DecodeString(delivery.InputDigest)
		if len(delivery.ID) == 0 || len(delivery.ID) > 512 || err != nil || len(digest) != 32 {
			return errors.New("stable projection identity and SHA256 input digest required")
		}
		u := delivery.Update
		hosts := append([]repetition.Host(nil), u.Hosts...)
		if u.Host != nil {
			hosts = append(hosts, *u.Host)
		}
		for _, h := range hosts {
			refs = append(refs, h.URI, site.HTTPURL(h.Site))
			if h.Host != "" {
				refs = append(refs, site.HTTPURL(h.Host))
			}
		}
		for _, f := range u.Families {
			if f.Representative != "" {
				refs = append(refs, f.Representative)
			}
		}
	}
	return s.policy.GuardMany(refs, func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.update(func(tx *badger.Txn) error {
			for _, delivery := range deliveries {
				key := fmt.Sprintf("trap/projection-receipt/%x", sha256.Sum256([]byte(delivery.ID)))
				var receipt struct {
					Digest string `json:"digest"`
				}
				err := read(tx, key, &receipt)
				if err == nil {
					if receipt.Digest != delivery.InputDigest {
						return errors.New("projection delivery replay changed input")
					}
					continue
				}
				if err != badger.ErrKeyNotFound {
					return err
				}
				if err = s.enqueueRepeatedProjection(tx, delivery.Update); err != nil {
					return err
				}
				receipt.Digest = delivery.InputDigest
				if err = write(tx, key, receipt); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// Kept JSON-only so ordinary protection and state capture can inspect it without
// interpreting delivery identities as destinations.
func validateProjectionReceipt(raw []byte) error {
	var receipt struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return err
	}
	digest, err := hex.DecodeString(receipt.Digest)
	if err != nil || len(digest) != 32 {
		return errors.New("invalid projection receipt digest")
	}
	return nil
}
