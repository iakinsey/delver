package originfrontier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

type StoredRequest struct {
	Work    Work
	Outputs []types.Message
	Saved   bool
}

const storedColumns = `r.id,r.url,o.origin,o.site,r.source,r.scope,r.depth,r.hops,r.repeated,r.message_id,r.request_id,r.queued_at,r.extra,r.attempts,r.last_error,r.state,r.outputs,o.not_before`

func scanStored(scan func(...interface{}) error) (StoredRequest, error) {
	var row StoredRequest
	var raw []byte
	w := &row.Work
	err := scan(&w.ID, &w.URL, &w.Origin, &w.Site, &w.Source, &w.Scope, &w.Depth, &w.Hops, &w.Repeated, &w.MessageID, &w.RequestID, &w.QueuedAt, &w.Extra, &w.QueueAttempts, &w.LastError, &w.State, &raw, &w.ReadyAt)
	if err != nil {
		return row, err
	}
	row.Saved = raw != nil
	if raw != nil {
		err = json.Unmarshal(raw, &row.Outputs)
	}
	return row, err
}
func (s *OriginStore) ReadyPage(ctx context.Context, origin string, strategy Strategy, limit int) ([]StoredRequest, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("invalid native refill budget")
	}
	if err := ownsPhysical(ctx, s.read, s.token); err != nil {
		return nil, err
	}
	order := "r.depth,r.id"
	if strategy == DepthFirst {
		order = "r.depth DESC,r.id DESC"
	}
	rows, err := s.read.QueryContext(ctx, "SELECT "+storedColumns+" FROM requests r JOIN origins o ON o.oid=r.oid WHERE o.origin=? AND o.not_before=0 AND r.state=0 ORDER BY "+order+" LIMIT ?", origin, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredRequest{}
	for rows.Next() {
		row, err := scanStored(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
func (s *OriginStore) PendingCount(ctx context.Context) (int64, int64, int64, error) {
	var pending, failed, completed int64
	err := s.read.QueryRowContext(ctx, "SELECT pending,failed,completed FROM totals WHERE id=1").Scan(&pending, &failed, &completed)
	return pending, failed, completed, err
}
func (s *OriginStore) Save(ctx context.Context, id uint64, messageID string, outputs []types.Message) error {
	_, err := s.saveOutcome(ctx, id, messageID, outputs, nil)
	return err
}
func (s *OriginStore) saveOutcome(ctx context.Context, id uint64, messageID string, outputs []types.Message, backoff *OriginBackoff) (int64, error) {
	var until int64
	var uri string
	if err := s.read.QueryRowContext(ctx, "SELECT url FROM requests WHERE id=? AND message_id=? AND state=0", id, messageID).Scan(&uri); err != nil {
		return 0, err
	}
	clean := make([]types.Message, 0, len(outputs))
	locations := []string{uri}
	for _, out := range outputs {
		raw, err := s.policy.SanitizePayload(out.Message)
		if err != nil {
			return 0, err
		}
		if raw == nil && len(out.Message) > 0 {
			continue
		}
		out.Message = raw
		clean = append(clean, out)
		locations = append(locations, protection.PayloadURLs(raw)...)
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return 0, err
	}
	err = s.policy.GuardMany(locations, func() error {
		return s.mutate(ctx, func(tx *sql.Tx) error {

			var oid int64
			var prior []byte
			if err := tx.QueryRowContext(ctx, "SELECT oid,outputs FROM requests WHERE id=? AND message_id=? AND state=0", id, messageID).Scan(&oid, &prior); err != nil {
				return err
			}
			if backoff != nil && prior == nil {
				var e error
				until, e = s.applyOriginOutcome(ctx, tx, oid, clean, *backoff)
				if e != nil {
					return e
				}
			}
			r, err := tx.ExecContext(ctx, "UPDATE requests SET outputs=? WHERE id=? AND message_id=? AND state=0", raw, id, messageID)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("native delivery no longer pending")
			}
			return nil
		})
	})
	return until, err
}

func (s *OriginStore) Finish(ctx context.Context, id uint64, messageID string, success bool, lastError string, maxAttempts int) error {
	// Fetch/error details already belong to saved crawl records. The frontier
	// keeps retry state without another copy of free-form diagnostic URLs.
	lastError = "delivery failed"
	if maxAttempts < 1 {
		return errors.New("invalid retry limit")
	}
	var uri string
	if err := s.read.QueryRowContext(ctx, "SELECT url FROM requests WHERE id=? AND message_id=?", id, messageID).Scan(&uri); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	err := s.policy.Guard(uri, func() error {
		return s.mutate(ctx, func(tx *sql.Tx) error {
			var oid int64
			var stored string
			var state, attempts int
			err := tx.QueryRowContext(ctx, "SELECT oid,message_id,state,attempts FROM requests WHERE id=?", id).Scan(&oid, &stored, &state, &attempts)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if stored != messageID || state != 0 {
				return errors.New("stale native delivery completion")
			}
			if success {
				if _, err = tx.ExecContext(ctx, "DELETE FROM requests WHERE id=?", id); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE totals SET completed=completed+1 WHERE id=1"); err != nil {
					return err
				}
			} else {
				attempts++
				if attempts >= maxAttempts {
					state = 1
				}
				if _, err = tx.ExecContext(ctx, "UPDATE requests SET attempts=?,last_error=?,state=? WHERE id=?", attempts, lastError, state, id); err != nil {
					return err
				}
			}
			return refreshOrigin(ctx, tx, oid)
		})
	})
	if errors.Is(err, protection.ErrBlocked) {
		return s.Remove(ctx, []uint64{id})
	}
	return err
}

// Metadata can contain embedded locations, but ordinary IDs and JSON are not
// destinations. Do not feed non-URL strings to the fail-closed URL guard.
func nativeMetadataURLs(values ...string) []string {
	refs := []string{}
	for _, value := range values {
		protection.References(value, func(raw string) bool {
			u, err := url.Parse(raw)
			if err == nil && u.Hostname() != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
				refs = append(refs, raw)
			}
			return false
		})
	}
	return refs
}

// nativeCounters reads the admission/staging checkpoint atomically. Separate
// SELECTs could straddle promotion and temporarily hide or double-count work.
func (s *OriginStore) nativeCounters(ctx context.Context) (pending, failed, completed, staged int64, err error) {
	err = s.read.QueryRowContext(ctx, "SELECT pending,failed,completed,staged FROM totals WHERE id=1").Scan(&pending, &failed, &completed, &staged)
	return
}
