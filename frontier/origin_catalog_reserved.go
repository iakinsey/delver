package frontier

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

const catalogReservedPrefix = "mc/reserved/"

func catalogReservedKey(c Candidate, id uint64) []byte {
	return append(catalogID(catalogReservedPrefix, uint64(c.Sequence)), catalogNumber(id)...)
}
func catalogRemoveReserved(tx *badger.Txn, c Candidate, id uint64) error {
	key := catalogReservedKey(c, id)
	if err := orderRemove(tx, []byte(catalogReservedPrefix), key); err != nil {
		return err
	}
	return tx.Delete(key)
}
func catalogMirrorReserved(tx *badger.Txn, old, current Candidate, id uint64) error {
	if old.State == "reserved" && (current.State != "reserved" || old.Sequence != current.Sequence) {
		if err := catalogRemoveReserved(tx, old, id); err != nil {
			return err
		}
	}
	if current.State == "reserved" {
		key := catalogReservedKey(current, id)
		if err := orderSet(tx, []byte(catalogReservedPrefix), key, id); err != nil {
			return err
		}
		return tx.Set(key, catalogNumber(id))
	}
	return nil
}

// Recovery has no new-origin quota: the queue may already own this identity.
// Only current reservations are indexed, so an old publication history cannot
// consume the bounded recovery share before its first recoverable delivery.
func (s *Store) scanOriginReserved(ctx context.Context, cursor ScanCursor, limit int, ready func(message.FetcherRequest) (bool, error)) (page CandidatePage, err error) {
	page.Cursor = cursor
	if cursor.Done[0] {
		// Reservations can be created after an earlier selection saw this
		// stream empty (for example, a failed durable queue insertion).
		page.Cursor.After[0], page.Cursor.Done[0] = "", false
	}
	err = s.selectionView(func(tx *badger.Txn) error {
		root, e := orderRoot(tx, []byte(catalogReservedPrefix))
		if e != nil {
			return e
		}
		start := []byte(catalogReservedPrefix)
		if page.Cursor.After[0] != "" {
			start = append([]byte(page.Cursor.After[0]), 0)
		}
		for page.Inspected < limit {
			if e := ctx.Err(); e != nil {
				return e
			}
			key, id, e := orderLowerBound(tx, root, start)
			if e != nil {
				return e
			}
			if id == 0 {
				page.Cursor.Done[0] = true
				page.Complete = true
				break
			}
			page.Inspected++
			page.Cursor.After[0] = string(key)
			start = append(append([]byte{}, key...), 0)
			var c Candidate
			if e := catalogRead(tx, catalogID("mc/url/", id), &c); e != nil {
				return e
			}
			if c.State != "reserved" || !validCatalogReservedKey(key) || binary.BigEndian.Uint64(key[len(catalogReservedPrefix):]) != uint64(c.Sequence) || binary.BigEndian.Uint64(key[len(catalogReservedPrefix)+8:]) != id {
				return fmt.Errorf("invalid reserved-origin identity")
			}
			if e := s.policy.Check(c.Request.URI); errors.Is(e, protection.ErrBlocked) {
				page.PolicyDeferred++
				continue
			} else if e != nil {
				return e
			}
			if s.trapBlocked(tx, c.Request.URI) {
				page.Trapped = append(page.Trapped, c)
				continue
			}
			if util.URLFileExcluded(c.Request.URI, s.params.ExcludedExtensions) {
				page.Excluded = append(page.Excluded, c)
				continue
			}
			eligible, deferred, e := s.publicationCandidateReady(c.Request, []func(message.FetcherRequest) (bool, error){ready})
			if e != nil {
				return e
			}
			if deferred {
				page.HostDeferred++
			}
			if eligible {
				page.Candidates = append(page.Candidates, c)
			}
		}
		return nil
	})
	return page, err
}
func validCatalogReservedKey(key []byte) bool {
	return len(key) == len(catalogReservedPrefix)+16 && string(key[:len(catalogReservedPrefix)]) == catalogReservedPrefix
}
