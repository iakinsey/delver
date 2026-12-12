package originfrontier

// PageEvents is the durable admission spine for the resident-owner experiment.
// It persists bounded discovery events, not a row/index mutation for every URL.
// The consumer owns scheduling and must checkpoint applied state before retiring
// events. It is not yet a complete queue backend or a production constructor.
import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

const maximumPageEventBytes = 4 << 20

type PageEvent struct {
	Sequence  int64
	Completed [16]byte
	Identity  string
	Work      []Work
}
type pageEventCommand struct {
	queued time.Time
	ctx    context.Context
	apply  func(*sql.Tx) error
	reply  chan error
}
type PageEvents struct {
	controller atomic.Pointer[flow.Controller]
	db         *sql.DB
	read       *sql.DB
	policy     *protection.Policy
	token      string
	buckets    map[int]bool // immutable after construction
	commands   chan pageEventCommand
	stop, done chan struct{}
	closed     atomic.Bool
}

func OpenPageEvents(ctx context.Context, path, token string, buckets []int, cacheMiB int, policy *protection.Policy) (*PageEvents, error) {
	if token == "" || policy == nil || cacheMiB < 1 || cacheMiB > 64 || len(buckets) == 0 {
		return nil, errors.New("bounded cache, ownership and protection required")
	}
	owned := map[int]bool{}
	for _, b := range buckets {
		if b < 0 || b >= 4096 || owned[b] {
			return nil, errors.New("invalid page-event ownership")
		}
		owned[b] = true
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = url.Values{"_journal_mode": {"WAL"}, "_synchronous": {"FULL"}, "_cache_size": {fmt.Sprint(-cacheMiB * 1024 / 2)}, "_busy_timeout": {"5000"}}.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*PageEvents, error) { db.Close(); return nil, err }
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS page_format(version INTEGER NOT NULL); INSERT INTO page_format SELECT 1 WHERE NOT EXISTS(SELECT 1 FROM page_format);
 CREATE TABLE IF NOT EXISTS page_owner(id INTEGER PRIMARY KEY CHECK(id=1),token TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS page_events(sequence INTEGER PRIMARY KEY AUTOINCREMENT,identity TEXT UNIQUE NOT NULL,digest BLOB NOT NULL,payload BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS page_checkpoint(id INTEGER PRIMARY KEY CHECK(id=1),through INTEGER NOT NULL,payload BLOB NOT NULL);`)
	if err != nil {
		return fail(err)
	}
	var version int
	if err = db.QueryRowContext(ctx, "SELECT version FROM page_format").Scan(&version); err != nil || (version != 1 && version != 2 && version != 3 && version != 4 && version != 5 && version != 6 && version != 8) {
		return fail(fmt.Errorf("unsupported page-event format %d: %v", version, err))
	}
	if _, err = db.ExecContext(ctx, "INSERT OR IGNORE INTO page_owner(id,token) VALUES(1,?)", token); err != nil {
		return fail(err)
	}
	var owner string
	if err = db.QueryRowContext(ctx, "SELECT token FROM page_owner WHERE id=1").Scan(&owner); err != nil {
		return fail(err)
	}
	if owner != token {
		return fail(ErrFenced)
	}

	if version == 1 {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		_, e = tx.ExecContext(ctx, "ALTER TABLE page_events ADD COLUMN completed BLOB NOT NULL DEFAULT X'00000000000000000000000000000000'")
		if e == nil {
			_, e = tx.ExecContext(ctx, "UPDATE page_format SET version=2")
		}
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
		version = 2
	}

	if version == 2 {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		if _, e = tx.ExecContext(ctx, pageDeliverySchema); e == nil {
			_, e = tx.ExecContext(ctx, "UPDATE page_format SET version=3")
		}
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
	}

	if version <= 3 {
		// Earlier scratch fixtures had no persistent totals. Do not silently give
		// them zero counters or run an unbounded startup reconstruction.
		var n int
		if e := db.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM page_events LIMIT 1)").Scan(&n); e != nil {
			return fail(e)
		}
		if n != 0 {
			return fail(errors.New("experimental page formats before 4 require explicit offline conversion"))
		}
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		if _, e = tx.ExecContext(ctx, pageTotalsSchema); e == nil {
			_, e = tx.ExecContext(ctx, "UPDATE page_format SET version=4")
		}
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
	}

	if version <= 4 {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		if _, e = tx.ExecContext(ctx, pageFailedSchema); e == nil {
			_, e = tx.ExecContext(ctx, "UPDATE page_format SET version=5")
		}
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
	}

	if version <= 5 {
		if _, err = db.ExecContext(ctx, "UPDATE page_format SET version=6"); err != nil {
			return fail(err)
		}
	}

	if version <= 6 {
		tx, e := db.BeginTx(ctx, nil)
		if e != nil {
			return fail(e)
		}
		if _, e = tx.ExecContext(ctx, pageOriginSchema); e == nil {
			_, e = tx.ExecContext(ctx, "UPDATE page_format SET version=8")
		}
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
	}

	var current string
	if err = db.QueryRowContext(ctx, "SELECT token FROM page_owner WHERE id=1").Scan(&current); err != nil {
		return fail(err)
	}
	if current != token {
		return fail(ErrFenced)
	}
	params := u.Query()
	params.Set("mode", "ro")
	params.Set("_query_only", "true")
	params.Set("_cache_size", fmt.Sprint(-cacheMiB*1024/4))
	u.RawQuery = params.Encode()
	reader, e := sql.Open("sqlite3", u.String())
	if e != nil {
		return fail(e)
	}
	reader.SetMaxOpenConns(2)
	reader.SetMaxIdleConns(2)
	if e = reader.PingContext(ctx); e != nil {
		reader.Close()
		return fail(e)
	}
	p := &PageEvents{read: reader, db: db, policy: policy, token: token, buckets: owned, commands: make(chan pageEventCommand, 32), stop: make(chan struct{}), done: make(chan struct{})}
	go p.run()
	return p, nil
}
func (p *PageEvents) run() {
	defer close(p.done)
	defer p.db.Close()
	defer p.read.Close()
	for {
		select {
		case <-p.stop:
			return
		case c := <-p.commands:
			p.measure("frontier_page_write_wait", time.Since(c.queued))
			err := func() error {
				begin := time.Now()
				tx, err := p.db.BeginTx(c.ctx, nil)
				p.measure("frontier_page_write_begin", time.Since(begin))
				if err != nil {
					return err
				}
				defer tx.Rollback()
				var token string
				if err = tx.QueryRowContext(c.ctx, "SELECT token FROM page_owner WHERE id=1").Scan(&token); err != nil {
					return err
				}
				if token != p.token {
					return ErrFenced
				}
				applyAt := time.Now()
				err = c.apply(tx)
				p.measure("frontier_page_write_apply", time.Since(applyAt))
				if err != nil {
					return err
				}
				commitAt := time.Now()
				err = tx.Commit()
				p.measure("frontier_page_write_commit", time.Since(commitAt))
				return err
			}()
			c.reply <- pageTransactionError(c.ctx, err)
		}
	}
}
func (p *PageEvents) transact(ctx context.Context, apply func(*sql.Tx) error) error {
	c := pageEventCommand{queued: time.Now(), ctx: ctx, apply: apply, reply: make(chan error, 1)}
	select {
	case <-p.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case p.commands <- c:
	}
	// Once accepted, do not let a policy fence end while its write is still active.
	select {
	case err := <-c.reply:
		return err
	case <-p.done:
		return ErrClosed
	}
}
func (p *PageEvents) Close() error {
	if p.closed.CompareAndSwap(false, true) {
		close(p.stop)
	}
	<-p.done
	return nil
}

func (p *PageEvents) Append(ctx context.Context, identity string, work []Work) (PageEvent, error) {
	result := PageEvent{Identity: identity}
	if identity == "" || len(identity) > 256 || len(nativeMetadataURLs(identity)) != 0 || len(work) == 0 || len(work) > 128 {
		return result, errors.New("bounded event identity and 1–128 work items required")
	}
	clean := append([]Work(nil), work...)
	refs := make([]string, 0, len(clean)*3)
	for i, w := range clean {
		u, err := url.Parse(w.URL)
		if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || w.Site != site.Key(w.URL) || w.Origin != u.Scheme+"://"+u.Host || w.Depth < 0 || w.Hops < 0 {
			return result, errors.New("invalid event work")
		}
		if !p.buckets[readyBucket(w.Site, 4096)] {
			return result, ErrFenced
		}
		if len(nativeMetadataURLs(w.MessageID, w.RequestID)) != 0 {
			return result, errors.New("event identity contains destination")
		}
		for _, ref := range []*string{&clean[i].Source, &clean[i].Scope} {
			if *ref != "" {
				if err = p.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
					*ref = ""
				} else if err != nil {
					return result, err
				}
			}
		}
		refs = append(refs, clean[i].URL, clean[i].Source, clean[i].Scope)
		refs = append(refs, nativeMetadataURLs(clean[i].Extra, clean[i].LastError)...)
	}
	raw, err := encodePage(clean)
	if err != nil {
		return result, err
	}
	if len(raw) > maximumPageEventBytes {
		return result, errors.New("page event exceeds byte limit")
	}
	digest := sha256.Sum256(raw)
	err = p.policy.GuardMany(refs, func() error {
		return p.transact(ctx, func(tx *sql.Tx) error {
			// Replay checks one delivery event, never one lookup per URL.
			var old, mask, previous []byte
			e := tx.QueryRowContext(ctx, "SELECT sequence,digest,completed,payload FROM page_events WHERE identity=?", identity).Scan(&result.Sequence, &old, &mask, &previous)
			if e == nil {
				if len(mask) != 16 {
					return errors.New("invalid completion bitmap")
				}
				copy(result.Completed[:], mask)
				if string(old) != string(digest[:]) {
					prior, decodeErr := decodePage(previous)
					if decodeErr != nil || !slices.Equal(prior, clean) {
						return errors.New("page-event replay changed payload")
					}
				}
				return nil
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if e := tx.QueryRowContext(ctx, "INSERT INTO page_events(identity,digest,payload) VALUES(?,?,?) RETURNING sequence", identity, digest[:], raw).Scan(&result.Sequence); e != nil {
				return e
			}
			if e = addPageOrigins(ctx, tx, result.Sequence, clean, [16]byte{}); e != nil {
				return e
			}
			_, e = tx.ExecContext(ctx, "UPDATE page_totals SET pending=pending+? WHERE id=1", len(clean))
			return e
		})
	})
	if err != nil {
		return result, err
	}
	result.Work = clean
	return result, nil
}

// Read returns at most 128 work items, regardless of event count or payload
// size. Events are indivisible; callers advance only through the final returned
// sequence. An omitted next event is returned on the next call.
func (p *PageEvents) Read(ctx context.Context, after int64) ([]PageEvent, error) {
	var out []PageEvent
	err := p.view(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT sequence,identity,payload,completed FROM page_events WHERE sequence>? ORDER BY sequence LIMIT 128", after)
		if err != nil {
			return err
		}
		defer rows.Close()
		count := 0
		for count < 128 && rows.Next() {
			var e PageEvent
			var raw, mask []byte
			if err = rows.Scan(&e.Sequence, &e.Identity, &raw, &mask); err != nil {
				return err
			}
			if len(mask) != 16 {
				return errors.New("invalid page completion bitmap")
			}
			copy(e.Completed[:], mask)
			if len(raw) > maximumPageEventBytes {
				return errors.New("oversized persisted page event")
			}
			if err = decodeIntoPage(raw, &e.Work); err != nil {
				return err
			}
			if len(e.Work) == 0 || len(e.Work) > 128 {
				return errors.New("invalid persisted page event")
			}
			if count+len(e.Work) > 128 {
				break
			}
			count += len(e.Work)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// Cleanup visits at most 128 work items in sequence order. The operation owner
// persists the returned cursor. Rewriting/deleting the event and its replay
// digest is one durable transaction. A blocked source is removed independently
// of its allowed destinations. This includes obsolete, not-yet-retired events.
func (p *PageEvents) Cleanup(ctx context.Context, after int64, match func(string) bool, remove bool) (cursor int64, scanned, deleted, rewritten int, done bool, err error) {
	cursor = after
	if match == nil {
		err = errors.New("page cleanup matcher required")
		return
	}
	err = p.transact(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, "SELECT sequence,identity,payload,completed FROM page_events WHERE sequence>? ORDER BY sequence LIMIT 128", after)
		if e != nil {
			return e
		}
		events := []PageEvent{}
		count := 0
		for rows.Next() {
			var event PageEvent
			var raw, mask []byte
			if e = rows.Scan(&event.Sequence, &event.Identity, &raw, &mask); e != nil {
				break
			}
			if len(mask) != 16 {
				return errors.New("invalid page completion bitmap")
			}
			copy(event.Completed[:], mask)
			if len(raw) > maximumPageEventBytes {
				e = errors.New("oversized persisted page event")
				break
			}
			if e = decodeIntoPage(raw, &event.Work); e != nil {
				break
			}
			if len(event.Work) == 0 || len(event.Work) > 128 {
				e = errors.New("invalid persisted page event")
				break
			}
			if count+len(event.Work) > 128 {
				break
			}
			count += len(event.Work)
			events = append(events, event)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			return e
		}
		done = len(events) == 0
		for _, event := range events {
			keep := append([]Work(nil), event.Work...)
			changed := false
			for slot, w := range event.Work {
				if w.URL == "" && pageSlotDone(event.Completed, slot) {
					continue
				}
				clean, drop, change, e := cleanStoredRequest(StoredRequest{Work: w}, match)
				if e != nil {
					return e
				}
				scanned++
				if drop {
					if !pageSlotDone(event.Completed, slot) {
						if _, e := tx.ExecContext(ctx, "UPDATE page_totals SET pending=pending-1,purged=purged+1 WHERE id=1"); e != nil {
							return e
						}
					}
					deleted++
					keep[slot] = Work{}
					pageSetDone(&event.Completed, slot)
					changed = true
					continue
				}
				keep[slot] = clean.Work
				if change {
					rewritten++
					changed = true
				}
			}
			cleanedEvent := event
			cleanedEvent.Work = keep
			n, e := cleanPageOutboxes(ctx, tx, cleanedEvent, match, remove)
			if e != nil {
				return e
			}
			rewritten += n

			if changed {

				if e = updatePageOrigins(ctx, tx, event.Sequence, keep, event.Completed); e != nil {
					return e
				}
				if !remove {
					return errors.New("matching page-event metadata remains")
				}
				if pageAllDone(event.Completed, len(keep)) {
					if _, e = tx.ExecContext(ctx, "DELETE FROM page_events WHERE sequence=?", event.Sequence); e != nil {
						return e
					}
				} else {
					raw, e := encodePage(keep)
					if e != nil {
						return e
					}
					digest := sha256.Sum256(raw)
					if _, e = tx.ExecContext(ctx, "UPDATE page_events SET payload=?,digest=?,completed=? WHERE sequence=?", raw, digest[:], event.Completed[:], event.Sequence); e != nil {
						return e
					}
				}
			}
			cursor = event.Sequence
		}
		return nil
	})
	if err != nil {
		cursor = after
		scanned, deleted, rewritten = 0, 0, 0
		done = false
	}
	return
}

func (p *PageEvents) measure(name string, elapsed time.Duration) {
	if c := p.controller.Load(); c != nil {
		c.Measure(name, elapsed)
	}
}
