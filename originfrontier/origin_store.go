package originfrontier

// OriginStore is an independent physical-shard prototype, not an adapter to the
// old frontier. It stores pending URLs once, indexes their exact digest with full
// URL verification, and maintains one compact directory row per origin. Terminal
// URL history belongs to bounded scheduling memory, not this database.
import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/types"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	_ "github.com/mattn/go-sqlite3"
)

const originFormat = 8

var ErrFenced = errors.New("frontier bucket ownership fenced")

type originMutation struct {
	ctx   context.Context
	apply func(*sql.Tx) error
	admin func(*sql.DB) error
	done  chan error
}
type OriginStore struct {
	write, read *sql.DB
	commands    chan originMutation
	stop, done  chan struct{}
	token       string
	owned       map[int]bool
	closing     atomic.Bool
	policy      *protection.Policy
}
type OriginHead struct {
	Origin, Site     string
	Pending          int64
	Minimum, Maximum int
	First, Last      uint64
	NotBefore        int64
}

const originSchema = allocatorSchema + admissionPageSchema + `
CREATE TABLE IF NOT EXISTS format(version INTEGER NOT NULL);
INSERT INTO format SELECT 8 WHERE NOT EXISTS(SELECT 1 FROM format);
CREATE TABLE IF NOT EXISTS owner(id INTEGER PRIMARY KEY CHECK(id=1),token TEXT NOT NULL,epoch INTEGER NOT NULL DEFAULT 1,mode TEXT NOT NULL DEFAULT 'active');
CREATE TABLE IF NOT EXISTS buckets(bucket INTEGER PRIMARY KEY,token TEXT NOT NULL,epoch INTEGER NOT NULL DEFAULT 1,mode TEXT NOT NULL DEFAULT 'active');
CREATE TABLE IF NOT EXISTS origins(oid INTEGER PRIMARY KEY,origin TEXT UNIQUE NOT NULL,site TEXT NOT NULL,bucket INTEGER NOT NULL,pending INTEGER NOT NULL DEFAULT 0,min_depth INTEGER,min_id INTEGER,max_depth INTEGER,max_id INTEGER,not_before INTEGER NOT NULL DEFAULT 0,failures INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS ready_bfs ON origins(min_depth,min_id) WHERE pending>0 AND not_before=0;
CREATE INDEX IF NOT EXISTS ready_dfs ON origins(max_depth DESC,max_id DESC) WHERE pending>0 AND not_before=0;
CREATE INDEX IF NOT EXISTS origin_sites ON origins(site,origin);
CREATE INDEX IF NOT EXISTS ready_diverse ON origins(site,origin) WHERE pending>0 AND not_before=0;
CREATE INDEX IF NOT EXISTS ready_origin_page ON origins(origin) WHERE pending>0 AND not_before=0;
CREATE INDEX IF NOT EXISTS delayed_origins ON origins(not_before,oid) WHERE pending>0 AND not_before>0;
CREATE INDEX IF NOT EXISTS origin_buckets ON origins(bucket,oid);
CREATE TABLE IF NOT EXISTS requests(id INTEGER PRIMARY KEY AUTOINCREMENT,digest BLOB NOT NULL,url TEXT NOT NULL,oid INTEGER NOT NULL,source TEXT NOT NULL,scope TEXT NOT NULL,depth INTEGER NOT NULL,hops INTEGER NOT NULL,repeated INTEGER NOT NULL,message_id TEXT NOT NULL,request_id TEXT NOT NULL,queued_at INTEGER NOT NULL,extra TEXT NOT NULL DEFAULT '',attempts INTEGER NOT NULL DEFAULT 0,last_error TEXT NOT NULL DEFAULT '',state INTEGER NOT NULL DEFAULT 0,outputs BLOB);
CREATE INDEX IF NOT EXISTS exact_pending_digest ON requests(digest);
CREATE INDEX IF NOT EXISTS requests_origin ON requests(oid,id);
CREATE INDEX IF NOT EXISTS origin_bfs ON requests(oid,depth,id) WHERE state=0;
CREATE INDEX IF NOT EXISTS origin_dfs ON requests(oid,depth DESC,id DESC) WHERE state=0;
CREATE TABLE IF NOT EXISTS totals(id INTEGER PRIMARY KEY CHECK(id=1),pending INTEGER NOT NULL DEFAULT 0,failed INTEGER NOT NULL DEFAULT 0,completed INTEGER NOT NULL DEFAULT 0,staged INTEGER NOT NULL DEFAULT 0);
INSERT OR IGNORE INTO totals(id) VALUES(1);
CREATE INDEX IF NOT EXISTS empty_origins ON origins(oid) WHERE pending=0 AND not_before=0;
CREATE INDEX IF NOT EXISTS failed_requests ON requests(state,id);
CREATE TRIGGER IF NOT EXISTS pending_insert AFTER INSERT ON requests BEGIN UPDATE origins SET pending=pending+(NEW.state=0) WHERE oid=NEW.oid; UPDATE totals SET pending=pending+(NEW.state=0),failed=failed+(NEW.state=1) WHERE id=1; END;
CREATE TRIGGER IF NOT EXISTS pending_delete AFTER DELETE ON requests BEGIN UPDATE origins SET pending=pending-(OLD.state=0) WHERE oid=OLD.oid; UPDATE totals SET pending=pending-(OLD.state=0),failed=failed-(OLD.state=1) WHERE id=1; END;
CREATE TRIGGER IF NOT EXISTS pending_state AFTER UPDATE OF state ON requests BEGIN UPDATE origins SET pending=pending+(NEW.state=0)-(OLD.state=0) WHERE oid=NEW.oid; UPDATE totals SET pending=pending+(NEW.state=0)-(OLD.state=0),failed=failed+(NEW.state=1)-(OLD.state=1) WHERE id=1; END;`

// OpenOriginStore creates only the named physical database. The caller assigns
// disjoint virtual buckets; an existing bucket with another token is rejected.
// This first screen uses FULL durability even for discoveries, to measure the
// physical model before considering any bounded frontier-loss policy.
func OpenOriginStore(ctx context.Context, path, token string, buckets []int, cacheMiB int, policy *protection.Policy) (*OriginStore, error) {
	return openOriginStore(ctx, path, token, buckets, cacheMiB, policy, false)
}
func OpenFrozenOriginStore(ctx context.Context, path, token string, buckets []int, cacheMiB int, policy *protection.Policy) (*OriginStore, error) {
	return openOriginStore(ctx, path, token, buckets, cacheMiB, policy, true)
}
func openOriginStore(ctx context.Context, path, token string, buckets []int, cacheMiB int, policy *protection.Policy, allowFrozen bool) (*OriginStore, error) {
	if token == "" || policy == nil || cacheMiB < 1 || cacheMiB > 1024 {
		return nil, errors.New("ownership, protection and bounded cache required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path}
	params := url.Values{"_journal_mode": {"WAL"}, "_synchronous": {"FULL"}, "_busy_timeout": {"5000"}, "_cache_size": {fmt.Sprint(-cacheMiB * 1024 / 2)}}
	uri.RawQuery = params.Encode()
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*OriginStore, error) { db.Close(); return nil, err }
	var existing string
	if e := db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name='format'").Scan(&existing); e == nil {
		var version int
		if e = db.QueryRowContext(ctx, "SELECT version FROM format").Scan(&version); e != nil {
			return fail(e)
		}
		if version == 5 {
			tx, e := db.BeginTx(ctx, nil)
			if e != nil {
				return fail(e)
			}
			if _, e = tx.ExecContext(ctx, "ALTER TABLE origins ADD COLUMN failures INTEGER NOT NULL DEFAULT 0"); e == nil {
				_, e = tx.ExecContext(ctx, "UPDATE format SET version=6")
			}
			if e != nil {
				tx.Rollback()
				return fail(e)
			}
			if e = tx.Commit(); e != nil {
				return fail(e)
			}
			version = 6
		}
		if version == 6 {
			tx, e := db.BeginTx(ctx, nil)
			if e != nil {
				return fail(e)
			}
			if _, e = tx.ExecContext(ctx, allocatorSchema); e == nil {
				var imported int
				e = tx.QueryRowContext(ctx, "SELECT count(*) FROM requests WHERE id>=?", nativeIDBase).Scan(&imported)
				if e == nil && imported > 0 {
					e = errors.New("legacy experimental high numeric IDs require explicit re-projection")
				}
			}
			if e == nil {
				_, e = tx.ExecContext(ctx, "UPDATE format SET version=7")
			}
			if e != nil {
				tx.Rollback()
				return fail(e)
			}
			if e = tx.Commit(); e != nil {
				return fail(e)
			}
			version = 7
		}
		if version == 7 {
			tx, e := db.BeginTx(ctx, nil)
			if e != nil {
				return fail(e)
			}
			if _, e = tx.ExecContext(ctx, "ALTER TABLE totals ADD COLUMN staged INTEGER NOT NULL DEFAULT 0"); e == nil {
				_, e = tx.ExecContext(ctx, admissionPageSchema)
			}
			if e == nil {
				_, e = tx.ExecContext(ctx, "UPDATE format SET version=8")
			}
			if e != nil {
				tx.Rollback()
				return fail(e)
			}
			if e = tx.Commit(); e != nil {
				return fail(e)
			}
			version = 8
		}

		if version != originFormat {
			return fail(fmt.Errorf("unsupported origin store format %d", version))
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return fail(e)
	}
	if _, err = db.ExecContext(ctx, originSchema); err != nil {
		return fail(err)
	}
	var version int
	if err = db.QueryRowContext(ctx, "SELECT version FROM format").Scan(&version); err != nil || version != originFormat {
		return fail(fmt.Errorf("unsupported origin store format %d: %v", version, err))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO owner(id,token) VALUES(1,?)", token); err != nil {
		tx.Rollback()
		return fail(err)
	}
	if err = ownsPhysical(ctx, tx, token, allowFrozen); err != nil {
		tx.Rollback()
		return fail(err)
	}
	for _, bucket := range buckets {
		if bucket < 0 || bucket >= 4096 {
			tx.Rollback()
			return fail(errors.New("invalid virtual bucket"))
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO buckets(bucket,token) VALUES(?,?)", bucket, token); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if err = ownsBucket(ctx, tx, bucket, token); err != nil {
			tx.Rollback()
			return fail(err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fail(err)
	}
	// Independent WAL readers do not wait for the writer's fsync. They supply
	// the bounded head cache; ordinary selection will not query this database.
	params.Set("mode", "ro")
	params.Set("_cache_size", fmt.Sprint(-cacheMiB*1024/4))
	uri.RawQuery = params.Encode()
	reader, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return fail(err)
	}
	reader.SetMaxOpenConns(2)
	owned := make(map[int]bool, len(buckets))
	for _, b := range buckets {
		owned[b] = true
	}
	s := &OriginStore{owned: owned, write: db, read: reader, token: token, policy: policy, commands: make(chan originMutation, 32), stop: make(chan struct{}), done: make(chan struct{})}
	go s.run()
	return s, nil
}
func (s *OriginStore) run() {
	defer close(s.done)
	defer s.write.Close()
	defer s.read.Close()
	for {
		select {
		case <-s.stop:
			return
		case job := <-s.commands:
			err := func() error {
				if job.admin != nil {
					return job.admin(s.write)
				}
				tx, err := s.write.BeginTx(job.ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if err = ownsPhysical(job.ctx, tx, s.token); err != nil {
					return err
				}
				if err = job.apply(tx); err != nil {
					return err
				}
				return tx.Commit()
			}()
			job.done <- err
		}
	}
}
func (s *OriginStore) mutate(ctx context.Context, fn func(*sql.Tx) error) error {
	c := originMutation{ctx: ctx, apply: fn, done: make(chan error, 1)}
	select {
	case s.commands <- c:
	case <-s.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-c.done:
		return err
	case <-s.done:
		return ErrClosed
	}
}
func (s *OriginStore) Close() error {
	if s.closing.CompareAndSwap(false, true) {
		close(s.stop)
	}
	<-s.done
	return nil
}
func ownsPhysical(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}, token string, allowFrozen ...bool) error {
	var got, mode string
	if err := tx.QueryRowContext(ctx, "SELECT token,mode FROM owner WHERE id=1").Scan(&got, &mode); err != nil {
		return err
	}
	if got != token || (mode != "active" && !(len(allowFrozen) > 0 && allowFrozen[0] && mode == "frozen")) {
		return ErrFenced
	}
	return nil
}

func ownsBucket(ctx context.Context, tx *sql.Tx, bucket int, token string) error {
	var got, mode string
	if err := tx.QueryRowContext(ctx, "SELECT token,mode FROM buckets WHERE bucket=?", bucket).Scan(&got, &mode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFenced
		}
		return err
	}
	if got != token || mode != "active" {
		return ErrFenced
	}
	return nil
}
func refreshOrigin(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE origins SET
 min_depth=(SELECT depth FROM requests WHERE oid=? AND state=0 ORDER BY depth,id LIMIT 1),
 min_id=(SELECT id FROM requests WHERE oid=? AND state=0 ORDER BY depth,id LIMIT 1),
 max_depth=(SELECT depth FROM requests WHERE oid=? AND state=0 ORDER BY depth DESC,id DESC LIMIT 1),
 max_id=(SELECT id FROM requests WHERE oid=? AND state=0 ORDER BY depth DESC,id DESC LIMIT 1)
 WHERE oid=?`, id, id, id, id, id)
	if err != nil {
		return err
	}
	// Completed history does not retain an origin directory entry. Failed
	// requests still own their origin until explicitly retried or removed.
	_, err = tx.ExecContext(ctx, "DELETE FROM origins WHERE oid=? AND pending=0 AND NOT EXISTS(SELECT 1 FROM requests WHERE oid=?)", id, id)
	return err
}
func (s *OriginStore) Offer(ctx context.Context, rows []Work) ([]Work, error) {
	if len(rows) > 128 {
		return nil, errors.New("origin mutation exceeds 128 requests")
	}
	prepared, locations, err := s.prepareOriginWork(rows)
	if err != nil {
		return nil, err
	}
	var result []Work
	err = s.policy.GuardMany(locations, func() error {
		return s.mutate(ctx, func(tx *sql.Tx) error { var err error; result, err = s.offerRows(ctx, tx, prepared); return err })
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *OriginStore) prepareOriginWork(rows []Work) ([]Work, []string, error) {
	if len(rows) > 128 {
		return nil, nil, errors.New("origin mutation exceeds 128 requests")
	}
	locations := []string{}
	prepared := append([]Work(nil), rows...)
	for i, w := range prepared {
		if len(nativeMetadataURLs(w.MessageID, w.RequestID)) > 0 {
			return nil, nil, errors.New("request identities must not contain destinations")
		}
		parsed, err := url.Parse(w.URL)
		if err != nil || parsed.User != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || site.Key(w.URL) != w.Site || parsed.Scheme+"://"+parsed.Host != w.Origin {
			return nil, nil, errors.New("invalid origin work")
		}
		for _, ref := range []*string{&prepared[i].Source, &prepared[i].Scope} {
			if *ref != "" {
				if err = s.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
					*ref = ""
				} else if err != nil {
					return nil, nil, err
				}
			}
		}
		locations = append(locations, prepared[i].URL, prepared[i].Source, prepared[i].Scope)
		locations = append(locations, nativeMetadataURLs(prepared[i].MessageID, prepared[i].RequestID, prepared[i].Extra)...)
	}
	return prepared, locations, nil
}

func (s *OriginStore) offerRows(ctx context.Context, tx *sql.Tx, prepared []Work) (result []Work, err error) {
	result = make([]Work, 0, len(prepared))
	changed := map[int64]bool{}
	checked := map[int]bool{}
	gates := map[int64]int64{}
	bindGate := func(w Work, oid int64) (Work, error) {
		until, ok := gates[oid]
		if !ok {
			if err := tx.QueryRowContext(ctx, "SELECT not_before FROM origins WHERE oid=?", oid).Scan(&until); err != nil {
				return w, err
			}
			gates[oid] = until
		}
		w.ReadyAt = until
		return w, nil
	}
	for _, w := range prepared {
		bucket := readyBucket(w.Site, 4096)
		if !checked[bucket] {
			if err := ownsBucket(ctx, tx, bucket, s.token); err != nil {
				return nil, err
			}
			checked[bucket] = true
		}
		digest := sha256.Sum256([]byte(w.URL))
		var old Work
		var oid int64
		err := tx.QueryRowContext(ctx, `SELECT id,oid,depth,hops,repeated,source,scope,message_id,request_id,queued_at,extra,attempts,last_error,state FROM requests WHERE digest=? AND url=?`, digest[:], w.URL).Scan(&old.ID, &oid, &old.Depth, &old.Hops, &old.Repeated, &old.Source, &old.Scope, &old.MessageID, &old.RequestID, &old.QueuedAt, &old.Extra, &old.QueueAttempts, &old.LastError, &old.State)
		if err == nil {
			if betterPath(w, old) {
				_, err = tx.ExecContext(ctx, "UPDATE requests SET depth=?,hops=?,source=?,scope=?,repeated=repeated AND ? WHERE id=?", w.Depth, w.Hops, w.Source, w.Scope, w.Repeated, old.ID)
				changed[oid] = true
			} else if !w.Repeated && old.Repeated {
				_, err = tx.ExecContext(ctx, "UPDATE requests SET repeated=0 WHERE id=?", old.ID)
			}
			if err != nil {
				return nil, err
			}
			if !betterPath(w, old) {
				w.Depth, w.Hops, w.Source, w.Scope = old.Depth, old.Hops, old.Source, old.Scope
			}
			w.ID = old.ID
			w.MessageID, w.RequestID, w.QueuedAt, w.Extra, w.QueueAttempts, w.LastError = old.MessageID, old.RequestID, old.QueuedAt, old.Extra, old.QueueAttempts, old.LastError
			w.Repeated = w.Repeated && old.Repeated
			w.State = old.State
			w, err = bindGate(w, oid)
			if err != nil {
				return nil, err
			}
			result = append(result, w)
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if w.ID > math.MaxInt64 {
			return nil, errors.New("unsupported imported ID")
		}

		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO origins(origin,site,bucket) VALUES(?,?,?)", w.Origin, w.Site, bucket); err != nil {
			return nil, err
		}
		if err = tx.QueryRowContext(ctx, "SELECT oid FROM origins WHERE origin=?", w.Origin).Scan(&oid); err != nil {
			return nil, err
		}
		if w.MessageID == "" {
			w.MessageID = string(types.NewV4())
		}
		if w.RequestID == "" {
			w.RequestID = string(types.NewV4())
		}
		if w.QueuedAt == 0 {
			w.QueuedAt = time.Now().UnixNano()
		}
		// Internal row IDs are local to this physical shard. Worker message
		// identities, not an encoded global URL ID, survive queue replay.
		if w.ID == 0 {
			var e error
			w.ID, e = allocateOriginID(ctx, tx, bucket)
			if e != nil {
				return nil, e
			}
		} else if e := retainOriginID(ctx, tx, bucket, w.ID); e != nil {
			return nil, e
		}
		internalID := w.ID
		_, err = tx.ExecContext(ctx, "INSERT INTO requests(id,digest,url,oid,source,scope,depth,hops,repeated,message_id,request_id,queued_at,extra,attempts,last_error) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", internalID, digest[:], w.URL, oid, w.Source, w.Scope, w.Depth, w.Hops, w.Repeated, w.MessageID, w.RequestID, w.QueuedAt, w.Extra, w.QueueAttempts, w.LastError)
		if err != nil {
			return nil, err
		}
		changed[oid] = true
		w, err = bindGate(w, oid)
		if err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	for oid := range changed {
		if err := refreshOrigin(ctx, tx, oid); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *OriginStore) Heads(ctx context.Context, strategy Strategy, limit int, now time.Time) ([]OriginHead, error) {
	if limit < 1 || limit > 4096 {
		return nil, errors.New("invalid head page size")
	}
	order := "o.min_depth,o.min_id"
	if strategy == DepthFirst {
		order = "o.max_depth DESC,o.max_id DESC"
	} else if strategy == HostDiverse || strategy == Adaptive {
		order = "o.site,o.origin"
	} else if strategy != BreadthFirst {
		return nil, errors.New("unsupported strategy")
	}
	if err := ownsPhysical(ctx, s.read, s.token); err != nil {
		return nil, err
	}
	rows, err := s.read.QueryContext(ctx, `SELECT o.origin,o.site,o.pending,o.min_depth,o.max_depth,o.min_id,o.max_id,o.not_before FROM origins o WHERE o.pending>0 AND o.not_before=0 ORDER BY `+order+` LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OriginHead{}
	for rows.Next() {
		var h OriginHead
		if err = rows.Scan(&h.Origin, &h.Site, &h.Pending, &h.Minimum, &h.Maximum, &h.First, &h.Last, &h.NotBefore); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
func (s *OriginStore) HeadWork(ctx context.Context, origin string, strategy Strategy, limit int) ([]Work, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("invalid origin work limit")
	}
	order := "r.depth,r.id"
	if strategy == DepthFirst {
		order = "r.depth DESC,r.id DESC"
	}
	if err := ownsPhysical(ctx, s.read, s.token); err != nil {
		return nil, err
	}
	rows, err := s.read.QueryContext(ctx, `SELECT r.id,r.url,o.origin,o.site,r.source,r.scope,r.depth,r.hops,r.repeated,r.message_id,r.request_id,r.queued_at,r.extra,r.attempts,r.last_error FROM requests r JOIN origins o ON o.oid=r.oid JOIN buckets b ON b.bucket=o.bucket WHERE o.origin=? AND o.not_before=0 AND r.state=0 AND b.mode='active' AND b.token=? ORDER BY `+order+` LIMIT ?`, origin, s.token, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Work{}
	for rows.Next() {
		var w Work
		if err = rows.Scan(&w.ID, &w.URL, &w.Origin, &w.Site, &w.Source, &w.Scope, &w.Depth, &w.Hops, &w.Repeated, &w.MessageID, &w.RequestID, &w.QueuedAt, &w.Extra, &w.QueueAttempts, &w.LastError); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
func (s *OriginStore) Remove(ctx context.Context, ids []uint64) error {
	if len(ids) > 128 {
		return errors.New("origin mutation exceeds 128 requests")
	}
	return s.mutate(ctx, func(tx *sql.Tx) error {
		changed := map[int64]bool{}
		for _, id := range ids {
			var oid int64
			var bucket int
			err := tx.QueryRowContext(ctx, "SELECT r.oid,o.bucket FROM requests r JOIN origins o ON o.oid=r.oid WHERE r.id=?", id).Scan(&oid, &bucket)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err = ownsBucket(ctx, tx, bucket, s.token); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM requests WHERE id=?", id); err != nil {
				return err
			}
			changed[oid] = true
		}
		for oid := range changed {
			if err := refreshOrigin(ctx, tx, oid); err != nil {
				return err
			}
		}
		return nil
	})
}

// Cooling changes one directory record, irrespective of its pending URL count.
func (s *OriginStore) NotBefore(ctx context.Context, origin string, until time.Time) error {
	value := int64(0)
	if !until.IsZero() {
		value = until.UnixNano()
	}
	return s.mutate(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE origins SET not_before=? WHERE origin=?", value, origin)
		return err
	})
}

// WakeDue is a bounded delayed-directory pass. Existing ready origins remain
// readable while this independent writer commits.
func (s *OriginStore) WakeDue(ctx context.Context, now time.Time, limit int) (int64, error) {
	if limit < 1 || limit > 128 {
		return 0, errors.New("invalid wake budget")
	}
	var n int64
	err := s.mutate(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "UPDATE origins SET not_before=0 WHERE oid IN (SELECT oid FROM origins WHERE pending>0 AND not_before>0 AND not_before<=? ORDER BY not_before,oid LIMIT ?)", now.UnixNano(), limit)
		if err != nil {
			return err
		}
		n, err = r.RowsAffected()
		return err
	})
	return n, err
}
