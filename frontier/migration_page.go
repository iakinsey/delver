package frontier

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// PrimaryMigrationPage is a bounded read of authoritative request metadata.
// Cursor identifies the last examined key, including blocked records. A caller
// advances its durable cursor only after the destination has committed the page.
// It is not a database backup and does not transfer delivery receipts or queues.
type PrimaryMigrationPage struct {
	Records []ReplayPrimaryRecord `json:"records"`
	Cursor  string                `json:"cursor"`
	Scanned int                   `json:"scanned"`
	Blocked int                   `json:"blocked"`
	Done    bool                  `json:"done"`
}

// ReadPrimaryMigrationPage never consults scheduling indexes or scans past the
// supplied physical-record budget. A quiescent source is required for a complete
// migration; the caller owns that lifecycle and the durable destination receipt.
func (s *Store) ReadPrimaryMigrationPage(ctx context.Context, cursor string, limit int) (page PrimaryMigrationPage, err error) {
	if limit < 1 || limit > 128 {
		return page, fmt.Errorf("migration page limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return page, err
	}
	fence := s.policy.WriteFence()
	err = s.view(func(tx *badger.Txn) error {
		prefix, e := primaryPrefix(tx)
		if e != nil {
			return e
		}
		start := []byte(prefix)
		if cursor != "" {
			key, e := hex.DecodeString(cursor)
			if e != nil || !strings.HasPrefix(string(key), prefix) {
				return fmt.Errorf("migration cursor does not match primary namespace")
			}
			start = append(key, 0)
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte(prefix)
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		page.Cursor = cursor
		for it.Seek(start); it.ValidForPrefix(opts.Prefix) && page.Scanned < limit; it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := it.Item().KeyCopy(nil)
			raw, e := it.Item().ValueCopy(nil)
			if e != nil {
				return e
			}
			var c Candidate
			if e = json.Unmarshal(raw, &c); e != nil {
				return e
			}
			if c.Sequence <= 0 {
				return fmt.Errorf("invalid primary sequence")
			}
			page.Cursor = hex.EncodeToString(key)
			page.Scanned++
			if e = s.policy.Check(c.Request.URI); errors.Is(e, protection.ErrBlocked) {
				page.Blocked++
				continue
			} else if e != nil {
				return e
			}
			blocked := func(uri string) bool { return errors.Is(s.policy.Check(uri), protection.ErrBlocked) }
			if clearProtectedRequestReferences(&c.Request, blocked) {
				c.NormalPinned = true
				c.Repeated = false
			}
			u, e := url.Parse(c.Request.URI)
			if e != nil || u.User != nil || u.Hostname() == "" {
				return fmt.Errorf("invalid primary request URL")
			}
			for _, ref := range []string{c.Request.Origin, c.Request.ScopeRoot} {
				if ref != "" {
					v, e := url.Parse(ref)
					if e != nil || v.User != nil {
						return fmt.Errorf("invalid primary reference")
					}
				}
			}
			id := uint64(c.Sequence)
			if prefix == "mc/url/" {
				if len(key) != len(prefix)+8 {
					return fmt.Errorf("invalid numeric primary identity")
				}
				id = binary.BigEndian.Uint64(key[len(prefix):])
			} else if string(key) != "u/"+c.Request.URI {
				return fmt.Errorf("primary URL identity mismatch")
			}
			ordering := map[string][]byte{}
			for _, strategy := range catalogStrategies(catalogClass(c)) {
				k := catalogOrdering(strategy, c)
				if strategy == 'h' {
					k = append(append([]byte(site.Key(c.Request.URI)), 0), k...)
				}
				ordering[string(strategy)] = k
			}
			// Error strings can include remote text. They do not control retry timing.
			c.LastFailure = ""
			page.Records = append(page.Records, ReplayPrimaryRecord{ID: id, Site: site.Key(c.Request.URI), HTTPOrigin: u.Scheme + "://" + u.Host, Ordering: ordering, Candidate: c, TrapExcluded: s.trapBlocked(tx, c.Request.URI)})
		}
		page.Done = !it.ValidForPrefix(opts.Prefix)
		return nil
	})
	if err == nil {
		err = fence()
	}
	if err != nil {
		return PrimaryMigrationPage{}, err
	}
	return page, nil
}
