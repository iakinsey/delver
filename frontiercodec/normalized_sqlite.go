package frontiercodec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Pending is the portable hot-state input. Payload contains the remaining
// request metadata, with URI removed: the normalized row stores URI once.
// Ordering bytes come from the captured traversal implementation, not a new
// approximation of traversal semantics.
type Pending struct {
	ID         int64             `json:"id"`
	URI        string            `json:"uri,omitempty"`
	Origin     string            `json:"origin,omitempty"`
	Site       string            `json:"site,omitempty"`
	Generation string            `json:"generation"`
	Class      int               `json:"class"`
	Queued     bool              `json:"queued"`
	Orders     map[string][]byte `json:"orders"`
	Payload    json.RawMessage   `json:"payload"`
}

type Head struct {
	ID     int64
	Origin string
	Site   string
	Order  []byte
}

func (s *SQLite) PrepareNormalized(ctx context.Context) error {
	if s.normalized.Load() {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=ON;
CREATE TABLE IF NOT EXISTS origins(origin TEXT PRIMARY KEY,site TEXT NOT NULL,ready_ns INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS delayed_origins ON origins(ready_ns,origin) WHERE ready_ns>0;
CREATE TABLE IF NOT EXISTS urls(id INTEGER PRIMARY KEY,uri TEXT NOT NULL,digest BLOB NOT NULL,origin TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS states(id INTEGER PRIMARY KEY,payload BLOB NOT NULL,generation TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS exact_lookup ON urls(digest);
CREATE TABLE IF NOT EXISTS pending(origin TEXT NOT NULL,class INTEGER NOT NULL,strategy TEXT NOT NULL,ordering BLOB NOT NULL,id INTEGER NOT NULL,PRIMARY KEY(origin,class,strategy,ordering,id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS pending_identity ON pending(id);
CREATE TABLE IF NOT EXISTS heads(origin TEXT NOT NULL,class INTEGER NOT NULL,strategy TEXT NOT NULL,ordering BLOB NOT NULL,id INTEGER NOT NULL,ready INTEGER NOT NULL,PRIMARY KEY(origin,class,strategy)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ordered_heads ON heads(class,strategy,ready,ordering,origin,id);`)
	if err == nil {
		s.normalized.Store(true)
	}
	return err
}

// ApplyNormalized is a screening primitive, not an application acknowledgment.
// One bounded transaction updates URL metadata and all affected origin heads.
func (s *SQLite) ApplyNormalized(ctx context.Context, rows []Pending) error {
	return s.applyNormalized(ctx, rows, nil)
}

func (s *SQLite) applyNormalized(ctx context.Context, rows []Pending, extra func(*sql.Tx) error) error {
	if len(rows) > 128 {
		return errors.New("normalized mutation exceeds 128 records")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type stream struct {
		origin   string
		class    int
		strategy string
	}
	affected := map[stream]bool{}
	for _, row := range rows {
		if row.ID <= 0 || row.URI == "" || row.Origin == "" || row.Site == "" || row.Class < 0 || row.Class > 3 {
			return errors.New("invalid normalized URL record")
		}
		var oldURI, oldOrigin, oldSite string
		var oldState []byte
		found := true
		err = tx.QueryRowContext(ctx, "SELECT u.uri,u.origin,o.site,s.payload FROM urls u LEFT JOIN states s ON s.id=u.id JOIN origins o ON o.origin=u.origin WHERE u.id=?", row.ID).Scan(&oldURI, &oldOrigin, &oldSite, &oldState)
		if err == sql.ErrNoRows {
			found = false
		} else if err != nil {
			return err
		}
		if found && (oldURI != row.URI || oldOrigin != row.Origin || oldSite != row.Site) {
			return errors.New("stable ID reassigned to another URL")
		}
		unchangedOrder := false
		if found && len(oldState) > 0 {
			var old Pending
			if err = json.Unmarshal(oldState, &old); err != nil {
				return err
			}
			unchangedOrder = old.Queued && row.Queued && old.Class == row.Class && equalOrders(old.Orders, row.Orders)
		}
		if !unchangedOrder {
			old, err := tx.QueryContext(ctx, "SELECT origin,class,strategy FROM pending WHERE id=?", row.ID)
			if err != nil {
				return err
			}
			for old.Next() {
				var st stream
				if err = old.Scan(&st.origin, &st.class, &st.strategy); err != nil {
					old.Close()
					return err
				}
				affected[st] = true
			}
			err = old.Err()
			old.Close()
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM pending WHERE id=?", row.ID); err != nil {
				return err
			}
		}
		digest := sha256.Sum256([]byte(row.URI))
		// Hash equality never substitutes for full URL equality.
		if !found {
			var existing int64
			err = tx.QueryRowContext(ctx, "SELECT id FROM urls WHERE digest=? AND uri=? LIMIT 1", digest[:], row.URI).Scan(&existing)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil && existing != row.ID {
				return errors.New("URL has conflicting stable identity")
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO urls VALUES(?,?,?,?)", row.ID, row.URI, digest[:], row.Origin); err != nil {
				return err
			}
		}
		_, payload, err := splitRecord(row)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO states VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload,generation=excluded.generation`, row.ID, payload, row.Generation); err != nil {
			return err
		}
		if !found {
			if _, err = tx.ExecContext(ctx, `INSERT INTO origins(origin,site) VALUES(?,?) ON CONFLICT(origin) DO UPDATE SET site=CASE WHEN origins.site='' THEN excluded.site ELSE origins.site END`, row.Origin, row.Site); err != nil {
				return err
			}
			var siteValue string
			if err = tx.QueryRowContext(ctx, "SELECT site FROM origins WHERE origin=?", row.Origin).Scan(&siteValue); err != nil {
				return err
			}
			if siteValue != row.Site {
				return errors.New("canonical site identity changed without migration")
			}
		}

		if !row.Queued || unchangedOrder {
			continue
		}
		for strategy, order := range row.Orders {
			if (strategy != "b" && strategy != "d" && strategy != "h" && strategy != "t") || len(order) == 0 || len(order) > 1024 {
				return errors.New("invalid traversal key")
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO pending VALUES(?,?,?,?,?)", row.Origin, row.Class, strategy, order, row.ID); err != nil {
				return err
			}
			affected[stream{row.Origin, row.Class, strategy}] = true
		}
	}
	// Stable ordering makes transaction replay and diagnostic traces comparable.
	streams := make([]stream, 0, len(affected))
	for st := range affected {
		streams = append(streams, st)
	}
	sort.Slice(streams, func(i, j int) bool { return fmt.Sprint(streams[i]) < fmt.Sprint(streams[j]) })
	for _, st := range streams {
		if _, err = tx.ExecContext(ctx, "DELETE FROM heads WHERE origin=? AND class=? AND strategy=?", st.origin, st.class, st.strategy); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO heads SELECT p.origin,p.class,p.strategy,p.ordering,p.id,(o.ready_ns=0) FROM pending p JOIN origins o ON o.origin=p.origin WHERE p.origin=? AND p.class=? AND p.strategy=? ORDER BY p.ordering,p.id LIMIT 1`, st.origin, st.class, st.strategy); err != nil {
			return err
		}
	}
	if extra != nil {
		if err := extra(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLite) LoadNormalized(ctx context.Context, id int64) (row Pending, err error) {
	var uri, origin, site string
	var state []byte
	err = s.db.QueryRowContext(ctx, "SELECT u.uri,u.origin,o.site,s.payload FROM urls u JOIN states s ON s.id=u.id JOIN origins o ON o.origin=u.origin WHERE u.id=?", id).Scan(&uri, &origin, &site, &state)
	if err == sql.ErrNoRows {
		return row, ErrNotFound
	}
	if err != nil {
		return row, err
	}
	if err = json.Unmarshal(state, &row); err != nil {
		return row, err
	}
	row.URI, row.Origin, row.Site = uri, origin, site
	return
}

func (s *SQLite) DelayOrigin(ctx context.Context, origin string, ready int64) error {
	if origin == "" || ready < 0 {
		return errors.New("invalid origin readiness")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO origins(origin,site,ready_ns) VALUES(?,'',?) ON CONFLICT(origin) DO UPDATE SET ready_ns=excluded.ready_ns", origin, ready); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE heads SET ready=? WHERE origin=?", ready == 0, origin); err != nil {
		return err
	}
	return tx.Commit()
}

// AdvanceDue uses the delayed-origin index; it never scans URL or head history.
// Seven origins affect at most 112 stream heads in one bounded transaction.
func (s *SQLite) AdvanceDue(ctx context.Context, now int64, limit int) (int, error) {
	if now < 0 || limit < 1 || limit > 7 {
		return 0, errors.New("due-origin budget must be 1–7")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT origin FROM origins WHERE ready_ns>0 AND ready_ns<=? ORDER BY ready_ns,origin LIMIT ?", now, limit)
	if err != nil {
		return 0, err
	}
	var origins []string
	for rows.Next() {
		var origin string
		if err = rows.Scan(&origin); err != nil {
			rows.Close()
			return 0, err
		}
		origins = append(origins, origin)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(origins) == 0 {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, origin := range origins {
		// The physical-shard owner serializes DelayOrigin against this wake.
		if _, err = tx.ExecContext(ctx, "UPDATE origins SET ready_ns=0 WHERE origin=?", origin); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE heads SET ready=1 WHERE origin=?", origin); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return len(origins), nil
}

// Heads reads only active origin heads. The admission predicate is evaluated
// before loading URL payloads. A busy origin does not hide its sibling origins.
func (s *SQLite) Heads(ctx context.Context, class int, strategy string, now int64, limit int, admit func(string) bool) ([]Head, error) {
	heads, _, err := s.HeadPage(ctx, class, strategy, now, nil, limit, admit)
	return heads, err
}

type SQLiteHeadCursor struct {
	Order  []byte
	Origin string
	ID     int64
}

// HeadPage bounds the visited directory rows as well as returned rows. A busy
// prefix advances a durable-compatible seek cursor instead of scanning every
// active origin in one admission call.
func (s *SQLite) HeadPage(ctx context.Context, class int, strategy string, now int64, after *SQLiteHeadCursor, limit int, admit func(string) bool) ([]Head, *SQLiteHeadCursor, error) {
	if limit < 1 || limit > 128 || admit == nil {
		return nil, nil, errors.New("bounded head limit and admission predicate required")
	}
	if _, err := s.AdvanceDue(ctx, now, 7); err != nil {
		return nil, nil, err
	}
	query := `SELECT h.id,h.origin,o.site,h.ordering FROM heads h JOIN origins o ON h.origin=o.origin WHERE h.class=? AND h.strategy=? AND h.ready=1`
	args := []interface{}{class, strategy}
	if after != nil {
		query += ` AND (h.ordering,h.origin,h.id)>(?,?,?)`
		args = append(args, after.Order, after.Origin, after.ID)
	}
	query += ` ORDER BY h.ordering,h.origin,h.id LIMIT 128`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []Head
	var cursor *SQLiteHeadCursor
	for rows.Next() {
		var head Head
		if err = rows.Scan(&head.ID, &head.Origin, &head.Site, &head.Order); err != nil {
			return nil, nil, err
		}
		cursor = &SQLiteHeadCursor{append([]byte(nil), head.Order...), head.Origin, head.ID}
		if admit(head.Origin) {
			out = append(out, head)
			if len(out) == limit {
				break
			}
		}
	}
	return out, cursor, rows.Err()
}
