package originfrontier

// Cleanup visits active/failed queue records, never retained crawl history.
// Native site cleanup can use origin_sites; arbitrary URL predicates use this
// bounded keyset pass. Its cursor can be persisted by the operation owner.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
)

type OriginCleanupPage struct {
	Cursor                      uint64
	Scanned, Deleted, Rewritten int
	Done                        bool
	DeletedIDs                  []uint64
	RewrittenRows               []StoredRequest
}

func (s *OriginStore) CleanupPage(ctx context.Context, after uint64, match func(string) bool, remove bool) (OriginCleanupPage, error) {
	result := OriginCleanupPage{Cursor: after}
	if match == nil {
		return result, errors.New("cleanup matcher required")
	}
	apply := func(tx interface {
		QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
	}) error {
		rows, err := tx.QueryContext(ctx, "SELECT "+storedColumns+" FROM requests r JOIN origins o ON o.oid=r.oid WHERE r.id>? ORDER BY r.id LIMIT 128", after)
		if err != nil {
			return err
		}
		page := []StoredRequest{}
		for rows.Next() {
			row, err := scanStored(rows.Scan)
			if err != nil {
				rows.Close()
				return err
			}
			page = append(page, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		result.Done = len(page) < 128
		for _, row := range page {
			result.Scanned++
			result.Cursor = row.Work.ID
			w := row.Work
			clean, drop, changed, err := cleanStoredRequest(row, match)
			if err != nil {
				return err
			}
			row = clean
			w = row.Work
			if !drop && !changed {
				continue
			}
			if !remove {
				return errors.New("matching native queue metadata remains")
			}
			writer := tx.(*sql.Tx)
			if drop {
				if _, err = writer.ExecContext(ctx, "DELETE FROM requests WHERE id=?", w.ID); err != nil {
					return err
				}
				result.Deleted++
				result.DeletedIDs = append(result.DeletedIDs, w.ID)
			} else {
				var raw interface{}
				if row.Saved {
					raw, err = json.Marshal(row.Outputs)
					if err != nil {
						return err
					}
				}
				_, err = writer.ExecContext(ctx, "UPDATE requests SET source=?,scope=?,last_error=?,extra=?,outputs=? WHERE id=?", w.Source, w.Scope, w.LastError, w.Extra, raw, w.ID)
				if err != nil {
					return err
				}
				row.Work = w
				result.RewrittenRows = append(result.RewrittenRows, row)
				result.Rewritten++
			}
			var oid int64
			if err = writer.QueryRowContext(ctx, "SELECT oid FROM origins WHERE origin=?", w.Origin).Scan(&oid); err != nil {
				return err
			}
			if err = refreshOrigin(ctx, writer, oid); err != nil {
				return err
			}
		}
		return nil
	}
	if remove {
		err := s.mutate(ctx, func(tx *sql.Tx) error { return apply(tx) })
		return result, err
	}
	if err := ownsPhysical(ctx, s.read, s.token); err != nil {
		return result, err
	}
	err := apply(s.read)
	return result, err
}

func cleanStoredRequest(row StoredRequest, match func(string) bool) (StoredRequest, bool, bool, error) {
	if match == nil {
		return row, false, false, errors.New("cleanup matcher required")
	}
	if match(row.Work.URL) {
		return row, true, false, nil
	}
	changed := false
	for _, ref := range []*string{&row.Work.Source, &row.Work.Scope, &row.Work.LastError, &row.Work.Extra} {
		if *ref != "" && protection.References(*ref, match) {
			*ref = ""
			changed = true
		}
	}
	if row.Saved {
		raw, err := json.Marshal(row.Outputs)
		if err != nil {
			return row, false, false, err
		}
		clean, rewritten, err := protection.SanitizeJSON(raw, match)
		if err != nil {
			return row, false, false, err
		}
		if rewritten {
			changed = true
			if err = json.Unmarshal(clean, &row.Outputs); err != nil {
				return row, false, false, err
			}
		}
	}
	return row, false, changed, nil
}
