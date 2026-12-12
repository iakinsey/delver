package frontier

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// TrapMigrationPage carries decisions and explicit exemptions separately. The
// cursor counts physical records, so filtering cannot turn a page into a scan.
type TrapMigrationPage struct {
	Decisions []TrapDecision
	Allowed   []string
	Cursor    string
	Scanned   int
	Done      bool
}

func (s *MigrationSource) ReadTrapMigrationPage(ctx context.Context, cursor string, limit int) (page TrapMigrationPage, err error) {
	if limit < 1 || limit > 128 {
		return page, fmt.Errorf("migration page limit must be 1–128")
	}
	start := []byte("trap/")
	if cursor != "" {
		key, e := hex.DecodeString(cursor)
		if e != nil || (!strings.HasPrefix(string(key), "trap/allow/") && !strings.HasPrefix(string(key), "trap/blocked/")) {
			return page, fmt.Errorf("invalid trap migration cursor")
		}
		start = append(key, 0)
	}
	page.Cursor = cursor
	fence := s.store.policy.WriteFence()
	err = s.store.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(start); it.ValidForPrefix([]byte("trap/")) && page.Scanned < limit; it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().KeyCopy(nil))
			if key < "trap/allow/" {
				it.Seek([]byte("trap/allow/"))
				if !it.ValidForPrefix([]byte("trap/")) {
					break
				}
				key = string(it.Item().KeyCopy(nil))
			}
			if !strings.HasPrefix(key, "trap/allow/") && key < "trap/blocked/" {
				it.Seek([]byte("trap/blocked/"))
				if !it.ValidForPrefix([]byte("trap/")) {
					break
				}
				key = string(it.Item().KeyCopy(nil))
			}
			if !strings.HasPrefix(key, "trap/allow/") && !strings.HasPrefix(key, "trap/blocked/") {
				page.Done = true
				break
			}
			page.Cursor = hex.EncodeToString([]byte(key))
			page.Scanned++
			if strings.HasPrefix(key, "trap/allow/") {
				canonical := strings.TrimPrefix(key, "trap/allow/")
				if canonical == "" || site.Key(site.HTTPURL(canonical)) != canonical {
					return fmt.Errorf("invalid trap exemption identity")
				}
				if e := s.store.policy.Check(site.HTTPURL(canonical)); errors.Is(e, protection.ErrBlocked) {
					continue
				} else if e != nil {
					return e
				}
				page.Allowed = append(page.Allowed, canonical)
				continue
			}
			if !strings.HasPrefix(key, "trap/blocked/") {
				continue
			}
			var d TrapDecision
			if e := it.Item().Value(func(raw []byte) error { return json.Unmarshal(raw, &d) }); e != nil {
				return e
			}
			if d.Site != strings.TrimPrefix(key, "trap/blocked/") {
				return fmt.Errorf("trap decision identity does not match its key")
			}
			if d.Reason == gatewayReason {
				var g GatewayCluster
				if e := read(tx, "trap/gateway/"+d.Family, &g); e == nil {
					d.Sites, d.Gateway = g.Members, &g
				} else if e != badger.ErrKeyNotFound {
					return e
				}
			}
			clean, _, e := report.PrepareTrapUpdates(s.store.policy, []report.TrapUpdate{{Site: d.Site, Decision: &d}})
			if e != nil {
				return e
			}
			if len(clean) > 0 && clean[0].Decision != nil {
				page.Decisions = append(page.Decisions, *clean[0].Decision)
			}
		}
		page.Done = page.Done || !it.ValidForPrefix([]byte("trap/"))
		return ctx.Err()
	})
	if err == nil {
		err = fence()
	}
	return page, err
}
