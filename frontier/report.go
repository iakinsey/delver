package frontier

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
	"strings"
)

// ReportPage reads bounded retained URL and staged-discovery records without
// changing scheduling state. The cursor remains valid when records disappear.
func (s *Store) ReportPage(ctx context.Context, cursor string, limit int) ([]report.URL, string, error) {
	return reportPage(ctx, s.db, cursor, limit)
}
func ReadReportPage(ctx context.Context, path, cursor string, limit int) ([]report.URL, string, error) {
	opts := badger.DefaultOptions(path).WithReadOnly(true).WithLogger(nil)
	db, e := badger.Open(opts)
	if e != nil {
		return nil, "", e
	}
	defer db.Close()
	return reportPage(ctx, db, cursor, limit)
}
func reportPage(ctx context.Context, db *badger.DB, cursor string, limit int) ([]report.URL, string, error) {
	out := []report.URL{}
	next := ""
	e := db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		primary, err := primaryPrefix(tx)
		if err != nil {
			return err
		}
		if primary == "mc/url/" {
			if strings.HasPrefix(cursor, "origin:") {
				raw, e := hex.DecodeString(strings.TrimPrefix(cursor, "origin:"))
				if e != nil {
					return fmt.Errorf("invalid report cursor")
				}
				cursor = string(raw)
			} else {
				cursor = ""
			}
		}
		for _, prefix := range []string{"staged/", primary} {
			if cursor != "" && ((primary == "u/" && cursor > prefix+"\xff") || (primary == "mc/url/" && prefix == "staged/" && strings.HasPrefix(cursor, primary))) {
				continue
			}
			seek := prefix
			if strings.HasPrefix(cursor, prefix) {
				seek = cursor + "\x00"
			}
			for it.Seek([]byte(seek)); it.ValidForPrefix([]byte(prefix)); it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				if len(out) >= limit {
					return nil
				}
				key := string(it.Item().Key())
				var req message.FetcherRequest
				if e := it.Item().Value(func(raw []byte) error {
					if prefix == primary {
						var c Candidate
						if e := json.Unmarshal(raw, &c); e != nil {
							return e
						}
						req = c.Request
						return nil
					}
					return json.Unmarshal(raw, &req)
				}); e != nil {
					return e
				}
				out = append(out, report.URL{URI: req.URI, Origin: req.Origin})
				next = key
				if primary == "mc/url/" {
					next = "origin:" + hex.EncodeToString([]byte(key))
				}
			}
		}
		next = ""
		return nil
	})
	return out, next, e
}
