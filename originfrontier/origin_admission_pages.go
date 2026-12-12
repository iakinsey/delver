package originfrontier

// Cold discovery events share their physical shard's transaction owner and
// database with admitted work. Discovery does not build URL/origin indexes.
// Promotion advances the event cursor and creates active records in ONE commit;
// a crash cannot leave a handoff between two stores. Only admitted work pays the
// per-request durable-output and retry costs.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
)

const admissionPageSchema = `CREATE TABLE IF NOT EXISTS admission_pages(sequence INTEGER PRIMARY KEY AUTOINCREMENT,digest BLOB UNIQUE NOT NULL,payload BLOB NOT NULL,position INTEGER NOT NULL DEFAULT 0,remaining INTEGER NOT NULL);`

func (s *OriginStore) Stage(ctx context.Context, work []Work) ([]Work, error) {
	if len(work) == 0 {
		return nil, nil
	}
	prepared, refs, err := s.prepareOriginWork(work)
	if err != nil {
		return nil, err
	}
	for _, w := range prepared {
		if !s.owned[readyBucket(w.Site, 4096)] {
			return nil, ErrFenced
		}
		if w.Depth < 0 || w.Hops < 0 {
			return nil, errors.New("negative staged path")
		}
	}
	raw, err := json.Marshal(prepared)
	if err != nil {
		return nil, err
	}
	if len(raw) > maximumPageEventBytes {
		return nil, errors.New("admission page exceeds byte limit")
	}
	digest := sha256.Sum256(raw)
	err = s.policy.GuardMany(refs, func() error {
		return s.mutate(ctx, func(tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO admission_pages(digest,payload,remaining) VALUES(?,?,?)", digest[:], raw, len(prepared))
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				var prior []byte
				if err = tx.QueryRowContext(ctx, "SELECT payload FROM admission_pages WHERE digest=?", digest[:]).Scan(&prior); err != nil {
					return err
				}
				if !bytes.Equal(prior, raw) {
					return errors.New("admission event digest collision or changed replay")
				}
				return nil
			}
			_, err = tx.ExecContext(ctx, "UPDATE totals SET staged=staged+? WHERE id=1", len(prepared))
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	return prepared, nil
}
func (s *OriginStore) StagedCount(ctx context.Context) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx, "SELECT staged FROM totals WHERE id=1").Scan(&n)
	return n, err
}

// Promote stages at most eight requests, revalidating current policy outside
// the transaction and at its authoritative write boundary. The small fixed unit
// bounds work independently of a discovery's size and historical backlog.
func (s *OriginStore) Promote(ctx context.Context, limit int) ([]Work, error) {
	if limit < 1 || limit > 8 {
		return nil, errors.New("promotion budget must be 1–8")
	}
	var sequence int64
	var raw []byte
	var position int
	err := s.read.QueryRowContext(ctx, "SELECT sequence,payload,position FROM admission_pages ORDER BY sequence LIMIT 1").Scan(&sequence, &raw, &position)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > maximumPageEventBytes {
		return nil, errors.New("oversized durable admission page")
	}
	var work []Work
	if err = json.Unmarshal(raw, &work); err != nil {
		return nil, err
	}
	if len(work) > 128 || position < 0 || position >= len(work) {
		return nil, errors.New("invalid durable admission cursor")
	}
	end := min(position+limit, len(work))
	prepared := make([]Work, 0, end-position)
	for _, w := range work[position:end] {
		if err = s.policy.Check(w.URL); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, err
		}
		clean, drop, _, e := cleanStoredRequest(StoredRequest{Work: w}, func(uri string) bool { return pageBlockedURL(s.policy, uri) })
		if e != nil {
			return nil, e
		}
		if !drop {
			prepared = append(prepared, clean.Work)
		}
	}
	prepared, refs, err := s.prepareOriginWork(prepared)
	if err != nil {
		return nil, err
	}
	var admitted []Work
	err = s.policy.GuardMany(refs, func() error {
		return s.mutate(ctx, func(tx *sql.Tx) error {
			var current int
			if e := tx.QueryRowContext(ctx, "SELECT position FROM admission_pages WHERE sequence=?", sequence).Scan(&current); errors.Is(e, sql.ErrNoRows) {
				return nil
			} else if e != nil {
				return e
			} else if current != position {
				return nil
			}
			var e error
			admitted, e = s.offerRows(ctx, tx, prepared)
			if e != nil {
				return e
			}
			if end == len(work) {
				_, e = tx.ExecContext(ctx, "DELETE FROM admission_pages WHERE sequence=?", sequence)
			} else {
				_, e = tx.ExecContext(ctx, "UPDATE admission_pages SET position=?,remaining=? WHERE sequence=?", end, len(work)-end, sequence)
			}
			if e != nil {
				return e
			}
			_, e = tx.ExecContext(ctx, "UPDATE totals SET staged=staged-? WHERE id=1", end-position)
			return e
		})
	})
	if err != nil {
		return nil, err
	}
	return admitted, nil
}

// CleanupAdmissionPage includes consumed prefixes still present in a partially
// promoted frame. Those are managed copies too, even though they no longer
// contribute to the staged count. Removing a prefix must not decrement pending
// work a second time.
func (s *OriginStore) CleanupAdmissionPage(ctx context.Context, after int64, match func(string) bool, remove bool) (cursor int64, scanned int, done bool, err error) {
	cursor = after
	if match == nil {
		err = errors.New("admission cleanup matcher required")
		return
	}
	apply := func(tx interface {
		QueryRowContext(context.Context, string, ...interface{}) *sql.Row
	}) error {
		var sequence int64
		var raw []byte
		var position int
		e := tx.QueryRowContext(ctx, "SELECT sequence,payload,position FROM admission_pages WHERE sequence>? ORDER BY sequence LIMIT 1", after).Scan(&sequence, &raw, &position)
		if errors.Is(e, sql.ErrNoRows) {
			done = true
			return nil
		}
		if e != nil {
			return e
		}
		if len(raw) > maximumPageEventBytes {
			return errors.New("oversized admission page")
		}
		var work []Work
		if e = json.Unmarshal(raw, &work); e != nil {
			return e
		}
		if len(work) > 128 || position < 0 || position >= len(work) {
			return errors.New("invalid admission page cursor")
		}
		keep := make([]Work, 0, len(work)-position)
		changed := false
		for i, w := range work {
			clean, drop, rewrite, e := cleanStoredRequest(StoredRequest{Work: w}, match)
			if e != nil {
				return e
			}
			scanned++
			changed = changed || drop || rewrite
			if i >= position && !drop {
				keep = append(keep, clean.Work)
			}
		}
		if changed {
			if !remove {
				return errors.New("matching cold admission metadata remains")
			}
			writer := tx.(*sql.Tx)
			if len(keep) == 0 {
				_, e = writer.ExecContext(ctx, "DELETE FROM admission_pages WHERE sequence=?", sequence)
			} else {
				raw, e = json.Marshal(keep)
				if e != nil {
					return e
				}
				// digest identifies the original discovery event, not the rewritten payload.
				_, e = writer.ExecContext(ctx, "UPDATE admission_pages SET payload=?,position=0,remaining=? WHERE sequence=?", raw, len(keep), sequence)
			}
			if e != nil {
				return e
			}
			_, e = writer.ExecContext(ctx, "UPDATE totals SET staged=staged-? WHERE id=1", len(work)-position-len(keep))
			if e != nil {
				return e
			}
		}
		cursor = sequence
		return nil
	}
	if remove {
		err = s.mutate(ctx, func(tx *sql.Tx) error { return apply(tx) })
	} else {
		if err = ownsPhysical(ctx, s.read, s.token); err == nil {
			err = apply(s.read)
		}
	}
	if err != nil {
		cursor = after
		scanned = 0
		done = false
	}
	return
}
