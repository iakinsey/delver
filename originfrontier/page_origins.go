package originfrontier

// Cold directory entries describe origin/page relationships, never individual
// URL scheduling rows. Payloads stay in the event pages. The directory lets the
// background reader skip an unavailable origin without decoding its URL tail.
import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

const pageOriginSchema = `
CREATE TABLE IF NOT EXISTS page_origin_refs(origin TEXT NOT NULL,sequence INTEGER NOT NULL,ready_at INTEGER NOT NULL,depth_min INTEGER NOT NULL,depth_max INTEGER NOT NULL,PRIMARY KEY(origin,sequence)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS page_origin_due ON page_origin_refs(ready_at,origin,sequence);
CREATE INDEX IF NOT EXISTS page_origin_ready ON page_origin_refs(origin,ready_at,sequence);
CREATE INDEX IF NOT EXISTS page_origin_breadth ON page_origin_refs(origin,ready_at,depth_min,sequence);
CREATE INDEX IF NOT EXISTS page_origin_depth ON page_origin_refs(origin,ready_at,depth_max DESC,sequence);
CREATE INDEX IF NOT EXISTS page_origin_sequence ON page_origin_refs(sequence,origin);
CREATE TABLE IF NOT EXISTS page_origin_heads(origin TEXT PRIMARY KEY,sequence INTEGER NOT NULL,ready_at INTEGER NOT NULL,breadth_sequence INTEGER NOT NULL,depth_sequence INTEGER NOT NULL) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS page_origin_head_ready ON page_origin_heads(ready_at,origin);
CREATE TABLE IF NOT EXISTS page_origin_migration(id INTEGER PRIMARY KEY CHECK(id=1),through INTEGER NOT NULL,ready INTEGER NOT NULL);
INSERT OR IGNORE INTO page_origin_migration SELECT 1,0,NOT EXISTS(SELECT 1 FROM page_events LIMIT 1);`

type PageOriginHead struct {
	ReadinessEpoch uint64
	Origin         string
	Sequence       int64
	ReadyAt        int64
}

type pageOriginSummary struct {
	ReadyAt            int64
	MinDepth, MaxDepth int
}

func pageOriginTimes(work []Work, completed [16]byte) map[string]pageOriginSummary {
	out := map[string]pageOriginSummary{}
	now := time.Now().UnixNano()
	for slot, w := range work {
		if w.URL == "" || pageSlotDone(completed, slot) {
			continue
		}
		ready := w.ReadyAt
		if ready <= now {
			ready = 0
		}
		old, found := out[w.Origin]
		if !found || ready < old.ReadyAt {
			out[w.Origin] = pageOriginSummary{ready, w.Depth, w.Depth}
		} else if ready == old.ReadyAt {
			old.MinDepth = min(old.MinDepth, w.Depth)
			old.MaxDepth = max(old.MaxDepth, w.Depth)
			out[w.Origin] = old
		}
	}
	return out
}
func refreshPageOrigin(ctx context.Context, tx *sql.Tx, origin string) error {
	var sequence, ready, breadth, depth int64
	err := tx.QueryRowContext(ctx, `SELECT a.sequence,a.ready_at,
 (SELECT sequence FROM page_origin_refs WHERE origin=a.origin AND ready_at=a.ready_at ORDER BY depth_min,sequence LIMIT 1),
 (SELECT sequence FROM page_origin_refs WHERE origin=a.origin AND ready_at=a.ready_at ORDER BY depth_max DESC,sequence LIMIT 1)
 FROM page_origin_refs a WHERE a.origin=? ORDER BY a.ready_at,a.sequence LIMIT 1`, origin).Scan(&sequence, &ready, &breadth, &depth)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, "DELETE FROM page_origin_heads WHERE origin=?", origin)
		return err
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO page_origin_heads(origin,sequence,ready_at,breadth_sequence,depth_sequence) VALUES(?,?,?,?,?) ON CONFLICT(origin) DO UPDATE SET sequence=excluded.sequence,ready_at=excluded.ready_at,breadth_sequence=excluded.breadth_sequence,depth_sequence=excluded.depth_sequence", origin, sequence, ready, breadth, depth)
	return err
}
func addPageOrigins(ctx context.Context, tx *sql.Tx, sequence int64, work []Work, completed [16]byte) error {
	for origin, ready := range pageOriginTimes(work, completed) {
		result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO page_origin_refs(origin,sequence,ready_at,depth_min,depth_max) VALUES(?,?,?,?,?)", origin, sequence, ready.ReadyAt, ready.MinDepth, ready.MaxDepth)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			if err = refreshPageOrigin(ctx, tx, origin); err != nil {
				return err
			}
		}
	}
	return nil
}
func updatePageOrigins(ctx context.Context, tx *sql.Tx, sequence int64, work []Work, completed [16]byte) error {
	rows, err := tx.QueryContext(ctx, "SELECT origin,ready_at,depth_min,depth_max FROM page_origin_refs WHERE sequence=?", sequence)
	if err != nil {
		return err
	}
	previous := map[string]pageOriginSummary{}
	for rows.Next() {
		var origin string
		var ready pageOriginSummary
		if err = rows.Scan(&origin, &ready.ReadyAt, &ready.MinDepth, &ready.MaxDepth); err != nil {
			break
		}
		previous[origin] = ready
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	active := pageOriginTimes(work, completed)
	for origin, old := range previous {
		ready, exists := active[origin]
		if exists && ready == old {
			continue
		}
		if exists {
			_, err = tx.ExecContext(ctx, "UPDATE page_origin_refs SET ready_at=?,depth_min=?,depth_max=? WHERE origin=? AND sequence=?", ready.ReadyAt, ready.MinDepth, ready.MaxDepth, origin, sequence)
		} else {
			_, err = tx.ExecContext(ctx, "DELETE FROM page_origin_refs WHERE origin=? AND sequence=?", origin, sequence)
		}
		if err != nil {
			return err
		}
		if err = refreshPageOrigin(ctx, tx, origin); err != nil {
			return err
		}
	}
	for origin, ready := range active {
		if _, exists := previous[origin]; exists {
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO page_origin_refs(origin,sequence,ready_at,depth_min,depth_max) VALUES(?,?,?,?,?)", origin, sequence, ready.ReadyAt, ready.MinDepth, ready.MaxDepth); err != nil {
			return err
		}
		if err = refreshPageOrigin(ctx, tx, origin); err != nil {
			return err
		}
	}
	return nil
}

// BuildOriginDirectory advances by at most 128 URL observations per commit.
// Concurrent appends already create their relationships; insertion is
// idempotent and every read/mutation here shares the writer transaction.
func (p *PageEvents) BuildOriginDirectory(ctx context.Context) (ready bool, err error) {
	var already int
	if err = p.view(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT ready FROM page_origin_migration WHERE id=1").Scan(&already)
	}); err != nil {
		return false, err
	}
	if already != 0 {
		return true, nil
	}
	err = p.transact(ctx, func(tx *sql.Tx) error {
		var cursor int64
		var done int
		if err := tx.QueryRowContext(ctx, "SELECT through,ready FROM page_origin_migration WHERE id=1").Scan(&cursor, &done); err != nil {
			return err
		}
		if done != 0 {
			ready = true
			return nil
		}
		rows, err := tx.QueryContext(ctx, "SELECT sequence,payload,completed FROM page_events WHERE sequence>? ORDER BY sequence LIMIT 128", cursor)
		if err != nil {
			return err
		}
		var events []PageEvent
		count := 0
		for count < 128 && rows.Next() {
			var event PageEvent
			var raw, mask []byte
			if err = rows.Scan(&event.Sequence, &raw, &mask); err != nil {
				break
			}
			if len(mask) != 16 {
				err = errors.New("invalid origin migration bitmap")
				break
			}
			copy(event.Completed[:], mask)
			event.Work, err = decodePage(raw)
			if err != nil {
				break
			}
			if count+len(event.Work) > 128 {
				break
			}
			count += len(event.Work)
			events = append(events, event)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, event := range events {
			if err = addPageOrigins(ctx, tx, event.Sequence, event.Work, event.Completed); err != nil {
				return err
			}
			cursor = event.Sequence
		}
		ready = len(events) == 0
		_, err = tx.ExecContext(ctx, "UPDATE page_origin_migration SET through=?,ready=? WHERE id=1", cursor, ready)
		return err
	})
	return
}

const readyOriginHeadSQL = "SELECT origin,CASE ? WHEN 'depth_first' THEN depth_sequence WHEN 'breadth_first' THEN breadth_sequence ELSE sequence END,ready_at FROM page_origin_heads WHERE (ready_at,origin)>(?,?) AND ready_at<=? ORDER BY ready_at,origin LIMIT ?"

// ReadyOriginHeads seeks the compact ready/delayed directory. Its work is
// bounded by returned origin heads, including when all other origins are
// delayed; it does not walk their URL pages or sort the complete directory.
func (p *PageEvents) ReadyOriginHeads(ctx context.Context, after PageOriginHead, limit int, strategies ...Strategy) (out []PageOriginHead, err error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("bounded origin head read required")
	}
	if after.Origin == "" {
		after.ReadyAt = math.MinInt64
	}
	strategy := HostDiverse
	if len(strategies) > 0 {
		strategy = strategies[0]
	}
	err = p.view(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, readyOriginHeadSQL, strategy, after.ReadyAt, after.Origin, time.Now().UnixNano(), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var head PageOriginHead
			if err = rows.Scan(&head.Origin, &head.Sequence, &head.ReadyAt); err != nil {
				return err
			}
			out = append(out, head)
		}
		return rows.Err()
	})
	return
}

// Promotion touches at most 32 compact origin/page headers. Once due, a page
// joins the ready stream; its old timestamp cannot leave it hidden forever
// behind pages whose original timestamps were zero.
func (p *PageEvents) PromoteDueOrigins(ctx context.Context, now int64) error {
	var next sql.NullInt64
	if err := p.view(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT ready_at FROM page_origin_refs WHERE ready_at>0 ORDER BY ready_at LIMIT 1").Scan(&next)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !next.Valid || next.Int64 > now {
		return nil
	}
	return p.transact(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT origin,sequence FROM page_origin_refs WHERE ready_at>0 AND ready_at<=? ORDER BY ready_at,origin,sequence LIMIT 32", now)
		if err != nil {
			return err
		}
		var due []PageOriginHead
		for rows.Next() {
			var head PageOriginHead
			if err = rows.Scan(&head.Origin, &head.Sequence); err != nil {
				break
			}
			due = append(due, head)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		origins := map[string]bool{}
		for _, head := range due {
			if _, err = tx.ExecContext(ctx, "UPDATE page_origin_refs SET ready_at=0 WHERE origin=? AND sequence=?", head.Origin, head.Sequence); err != nil {
				return err
			}
			origins[head.Origin] = true
		}
		for origin := range origins {
			if err = refreshPageOrigin(ctx, tx, origin); err != nil {
				return err
			}
		}
		return nil
	})
}
