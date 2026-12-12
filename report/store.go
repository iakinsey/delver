// Package report records run-scoped URL receipts and a directed graph of hosts.
// It is independent of traversal, frontier retention, and result sinks.
package report

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/net/idna"
)

type URL struct{ URI, Origin string }
type Writer interface {
	Discover(context.Context, []URL) error
	Response(context.Context, string, int) error
}
type Store struct {
	policy           *protection.Policy
	db               *sql.DB
	write            *sync.Mutex
	path             string
	writer           *ledgerWriter
	closeOnce        sync.Once
	closed           atomic.Bool
	closeErr         error
	nativeURLWriter  atomic.Pointer[nativeURLWriter]
	walPrefixCapable bool
	walPageSize      int64
}

// Handles for live workers, historical import and API reads share one writer
// mutex per ledger. SQLite's busy timeout alone does not guarantee admission
// between consecutive import batches.
type ledgerWriter struct {
	sync.Mutex
	waiting                 waitingWrites
	refs                    int
	coalescedCommitAttempts atomic.Int64
	coalescedCommittedCalls atomic.Int64
	checkpointMark          *walReadMark
	checkpointMarkActive    atomic.Int64
	checkpointPrefixPasses  atomic.Int64
	checkpointFullBarriers  atomic.Int64
	checkpointUnapplied     atomic.Int64
	nativeTxAdvanced        bool // owned by the existing serialized SQL writer
	nativeCommitAttempts    atomic.Int64
	nativeCommitOver250     atomic.Int64
	nativeCommitMaxNS       atomic.Int64
}

var ledgerWriters = struct {
	sync.Mutex
	values map[string]*ledgerWriter
}{values: map[string]*ledgerWriter{}}

func retainWriter(path string) *ledgerWriter {
	ledgerWriters.Lock()
	defer ledgerWriters.Unlock()
	w := ledgerWriters.values[path]
	if w == nil {
		w = &ledgerWriter{}
		ledgerWriters.values[path] = w
	}
	w.refs++
	return w
}
func releaseWriter(path string, w *ledgerWriter) {
	ledgerWriters.Lock()
	defer ledgerWriters.Unlock()
	w.refs--
	if w.refs == 0 {
		delete(ledgerWriters.values, path)
	}
}

type Counts struct {
	Known      int64 `json:"known"`
	Visited    int64 `json:"visited"`
	NotVisited int64 `json:"not_visited"`
	Hosts      int64 `json:"hosts"`
	Edges      int64 `json:"edges"`
	Revision   int64 `json:"revision"`
	Partial    bool  `json:"partial"`
}
type Host struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Known       int64  `json:"known"`
	Visited     int64  `json:"visited"`
	Connections int64  `json:"connections"`
	Cursor      string `json:"cursor,omitempty"`
}

// Count neighbors, not URLs or directed edges: a reciprocal link contributes
// one connected host. Both arms use the existing source/target indexes.
const hostConnections = `(SELECT COUNT(*) FROM (
 SELECT target AS peer FROM edges WHERE source=h.id
 UNION SELECT source FROM edges WHERE target=h.id
))`

func hostCursor(h Host) string { return fmt.Sprintf("connections:%d:%s", h.Connections, h.Name) }
func (s *Store) searchCursor(ctx context.Context, reader *protectedReader, after string) (int64, string, error) {
	if len(after) > 4096 {
		return 0, "", fmt.Errorf("host cursor too long")
	}
	if strings.HasPrefix(after, "connections:") {
		fields := strings.SplitN(strings.TrimPrefix(after, "connections:"), ":", 2)
		if len(fields) != 2 || fields[1] == "" {
			return 0, "", fmt.Errorf("invalid host cursor")
		}
		count, e := strconv.ParseInt(fields[0], 10, 64)
		if e != nil || count < 0 {
			return 0, "", fmt.Errorf("invalid host cursor")
		}
		return count, fields[1], nil
	}
	// Retain the hostname cursor accepted by older clients.
	var count int64
	e := reader.QueryRowContext(ctx, "SELECT "+visibleHostConnections+" FROM hosts h WHERE h.name=? AND report_visible_host(h.name)", after).Scan(&count)
	if e == sql.ErrNoRows {
		return 0, "", fmt.Errorf("invalid host cursor")
	}
	return count, after, e
}

func Normalize(raw string) (string, string, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil {
		return "", "", fmt.Errorf("invalid report URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("invalid report URL scheme")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	} else {
		host, e = idna.Lookup.ToASCII(host)
		if e != nil {
			return "", "", e
		}
	}
	u.Host = host
	if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	}
	original, _ := url.Parse(raw)
	p := original.Port()
	if p != "" && !((u.Scheme == "http" && p == "80") || (u.Scheme == "https" && p == "443")) {
		u.Host = net.JoinHostPort(host, p)
	}
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), host, nil
}
func Open(path string, partial bool) (*Store, error) {
	return openReport(path, partial, "sqlite3")
}

func openReport(path string, partial bool, driver string) (*Store, error) {
	var err error
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	writer := retainWriter(path)
	success := false
	defer func() {
		if !success {
			releaseWriter(path, writer)
		}
	}()
	writer.Lock()
	defer writer.Unlock()
	u := url.URL{Scheme: "file", Path: path}
	db, e := sql.Open(driver, u.String()+"?_journal_mode=WAL&_busy_timeout=5000&_synchronous=FULL&_cache_size=-2048&_foreign_keys=on&_secure_delete=on")
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &Store{db: db, path: path, writer: writer, write: &writer.Mutex}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		db.Close()
		return nil, err
	}
	if version == 1 {
		if partial {
			_, e = db.Exec("UPDATE meta SET partial=1 WHERE id=1")
		}
		if e != nil {
			db.Close()
			return nil, e
		}
		if e = s.ensureHostIdentity(); e != nil {
			db.Close()
			return nil, e
		}
		if e = s.ensureSiteHosts(context.Background()); e != nil {
			db.Close()
			return nil, e
		}
		if e = s.ensureRepeatedPages(); e != nil {
			db.Close()
			return nil, e
		}
		if e = s.ensureTrapDecisions(); e != nil {
			db.Close()
			return nil, e
		}
		if e = s.ensureRecords(); e != nil {
			db.Close()
			return nil, e
		}
		success = true
		return s, nil
	}
	_, e = db.Exec(`CREATE TABLE IF NOT EXISTS meta (id INTEGER PRIMARY KEY CHECK(id=1), known INTEGER NOT NULL DEFAULT 0, visited INTEGER NOT NULL DEFAULT 0, revision INTEGER NOT NULL DEFAULT 0, partial INTEGER NOT NULL DEFAULT 0, backfilled INTEGER NOT NULL DEFAULT 0, host_count INTEGER NOT NULL DEFAULT 0, edge_count INTEGER NOT NULL DEFAULT 0);
 INSERT OR IGNORE INTO meta(id,partial) VALUES(1,0);
 CREATE TABLE IF NOT EXISTS progress(key TEXT PRIMARY KEY,value TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS hosts (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, known INTEGER NOT NULL DEFAULT 0, visited INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS urls (key BLOB PRIMARY KEY, host INTEGER NOT NULL REFERENCES hosts(id), responded INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID;
 CREATE TABLE IF NOT EXISTS edges (source INTEGER NOT NULL REFERENCES hosts(id), target INTEGER NOT NULL REFERENCES hosts(id), PRIMARY KEY(source,target)) WITHOUT ROWID;
 CREATE INDEX IF NOT EXISTS incoming ON edges(target,source);
 CREATE TRIGGER IF NOT EXISTS new_url AFTER INSERT ON urls BEGIN UPDATE meta SET known=known+1 WHERE id=1; UPDATE hosts SET known=known+1 WHERE id=NEW.host; END;
 CREATE TRIGGER IF NOT EXISTS received AFTER UPDATE OF responded ON urls WHEN OLD.responded=0 AND NEW.responded=1 BEGIN UPDATE meta SET visited=visited+1 WHERE id=1; UPDATE hosts SET visited=visited+1 WHERE id=NEW.host; END;
 CREATE TRIGGER IF NOT EXISTS new_host AFTER INSERT ON hosts BEGIN UPDATE meta SET revision=revision+1,host_count=host_count+1 WHERE id=1; END;
 CREATE TRIGGER IF NOT EXISTS new_edge AFTER INSERT ON edges BEGIN UPDATE meta SET revision=revision+1,edge_count=edge_count+1 WHERE id=1; END;
 PRAGMA user_version=1;`)
	if e != nil {
		db.Close()
		return nil, e
	}
	if partial {
		_, e = db.Exec("UPDATE meta SET partial=1 WHERE id=1")
	}
	if e != nil {
		db.Close()
		return nil, e
	}
	if e = s.ensureHostIdentity(); e != nil {
		db.Close()
		return nil, e
	}
	if e = s.ensureSiteHosts(context.Background()); e != nil {
		db.Close()
		return nil, e
	}
	if e = s.ensureRepeatedPages(); e != nil {
		db.Close()
		return nil, e
	}
	if e = s.ensureTrapDecisions(); e != nil {
		db.Close()
		return nil, e
	}
	if e = s.ensureRecords(); e != nil {
		db.Close()
		return nil, e
	}
	success = true
	return s, nil
}
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.write.Lock()
		var markErr error
		if mark := s.writer.checkpointMark; mark != nil && mark.owner == s.db {
			markErr = s.releaseWALReadMarkLocked()
		}
		s.write.Unlock()
		s.closeErr = errors.Join(markErr, s.db.Close())
		releaseWriter(s.path, s.writer)
	})
	return s.closeErr
}
func hostID(ctx context.Context, tx *sql.Tx, name string, caches ...*writeCache) (int64, error) {
	if len(caches) > 0 {
		if id, ok := caches[0].hosts[name]; ok {
			return id, nil
		}
	}
	// A present name needs no speculative INSERT. Allocation is required only
	// for a genuinely new host, and its watermark commits with that host.
	var present int64
	lookup, lookupErr := cachedStmt(ctx, tx, "SELECT id FROM hosts WHERE name=?", caches)
	if lookupErr != nil {
		return 0, lookupErr
	}
	lookupErr = lookup.QueryRowContext(ctx, name).Scan(&present)
	if len(caches) == 0 {
		lookup.Close()
	}
	if lookupErr != nil && lookupErr != sql.ErrNoRows {
		return 0, lookupErr
	}
	if lookupErr == sql.ErrNoRows {
		if _, e := execWrite(ctx, tx, `INSERT INTO hosts(id,name) SELECT 1+max(coalesce((SELECT CAST(value AS INTEGER) FROM progress WHERE key='host-id-high-water'),0),coalesce((SELECT max(id) FROM hosts),0)),?`, caches, name); e != nil {
			return 0, e
		}
	}
	id := present
	var e error
	if lookupErr == sql.ErrNoRows {
		if len(caches) > 0 {
			stmt, err := cachedStmt(ctx, tx, "SELECT id FROM hosts WHERE name=?", caches)
			if err != nil {
				return 0, err
			}
			e = stmt.QueryRowContext(ctx, name).Scan(&id)
		} else {
			e = tx.QueryRowContext(ctx, "SELECT id FROM hosts WHERE name=?", name).Scan(&id)
		}
	}

	if e == nil {
		_, e = execWrite(ctx, tx, "INSERT OR IGNORE INTO site_hosts(host,site) VALUES(?,?)", caches, id, site.Key(name))
	}
	if e == nil && len(caches) > 0 {
		caches[0].hosts[name] = id
	}
	return id, e
}
func recordURL(ctx context.Context, tx *sql.Tx, raw string, received bool, caches ...*writeCache) (int64, error) {
	uri, name, e := Normalize(raw)
	if e != nil {
		return 0, e
	}
	return recordNormalizedURL(ctx, tx, uri, name, received, caches...)
}
func recordNormalizedURL(ctx context.Context, tx *sql.Tx, uri, name string, received bool, caches ...*writeCache) (int64, error) {
	id, e := hostID(ctx, tx, name, caches...)
	if e != nil {
		return 0, e
	}
	hash := sha256.Sum256([]byte(uri))
	if _, e = execWrite(ctx, tx, "INSERT OR IGNORE INTO urls(key,host) VALUES(?,?)", caches, hash[:], id); e != nil {
		return 0, e
	}
	if received {
		_, e = execWrite(ctx, tx, "UPDATE urls SET responded=1 WHERE key=? AND responded=0", caches, hash[:])
	}
	return id, e
}
func (s *Store) SetProtection(p *protection.Policy) { s.policy = p }
func (s *Store) Discover(ctx context.Context, urls []URL) error {
	if writer := s.nativeURLWriter.Load(); writer != nil {
		return writer.writer.Discover(ctx, urls)
	}
	return s.discover(ctx, urls, nil)
}
func (s *Store) discover(ctx context.Context, urls []URL, record *SavedRecord) error {
	if e := s.policy.HealthError(); e != nil {
		return e
	}
	filtered := make([]URL, 0, len(urls))
	for _, u := range urls {
		blocked := false
		for _, raw := range []string{u.URI, u.Origin} {
			if raw == "" {
				continue
			}
			if e := s.policy.Check(raw); e != nil {
				if errors.Is(e, protection.ErrBlocked) {
					blocked = true
				} else {
					return e
				}
			}
		}
		if !blocked {
			filtered = append(filtered, u)
		}
	}
	urls = filtered

	for start := 0; start < len(urls) || start == 0 && record != nil; start += 2048 {
		end := start + 2048
		if end > len(urls) {
			end = len(urls)
		}
		uris := []string{}
		if start == 0 && record != nil {
			uris = append(uris, record.URI)
			if record.Redirect != "" {
				uris = append(uris, record.Redirect)
			}
		}
		for _, u := range urls[start:end] {
			uris = append(uris, u.URI)
			if u.Origin != "" {
				uris = append(uris, u.Origin)
			}
		}
		if e := s.policy.GuardMany(uris, func() error {
			return s.batch(ctx, func(tx *sql.Tx) error {
				if err := requireLegacyURLWrites(ctx, tx); err != nil {
					return err
				}
				cache := newWriteCache()
				defer cache.close()
				origins := map[string]int64{}
				edges := map[[2]int64]bool{}
				for _, u := range urls[start:end] {
					uri, name, err := Normalize(u.URI)
					if err != nil {
						continue
					}
					target, e := recordNormalizedURL(ctx, tx, uri, name, false, cache)
					if e != nil {
						return e
					}
					if u.Origin == "" {
						continue
					}
					source, known := origins[u.Origin]
					if !known {
						_, name, err := Normalize(u.Origin)
						if err != nil {
							continue
						}
						source, err = hostID(ctx, tx, name, cache)
						if err != nil {
							return err
						}
						origins[u.Origin] = source
					}
					pair := [2]int64{source, target}
					if source != target && !edges[pair] {
						edges[pair] = true
						if _, e = execWrite(ctx, tx, "INSERT OR IGNORE INTO edges(source,target) VALUES(?,?)", []*writeCache{cache}, source, target); e != nil {
							return e
						}
					}
				}
				if start == 0 && record != nil {
					return s.insertRecord(ctx, tx, *record, cache)
				}
				return nil
			})
		}); e != nil {
			if errors.Is(e, protection.ErrBlocked) {
				return protection.ErrChanged
			}
			return e
		}
	}
	return nil
}
func (s *Store) batch(ctx context.Context, fn func(*sql.Tx) error) error {
	s.write.Lock()
	defer s.write.Unlock()
	return transaction(ctx, s.db, fn)
}
func (s *Store) Response(ctx context.Context, uri string, status int) error {
	if e := s.policy.Check(uri); e != nil {
		if errors.Is(e, protection.ErrBlocked) {
			return nil
		}
		return e
	}
	if status < 100 || status > 599 {
		return nil
	}
	if writer := s.nativeURLWriter.Load(); writer != nil {
		return writer.writer.Response(ctx, uri, status)
	}
	return s.policy.Guard(uri, func() error {
		return s.coalesced(ctx, func(tx *sql.Tx) error {
			if err := requireLegacyURLWrites(ctx, tx); err != nil {
				return err
			}
			_, e := recordURL(ctx, tx, uri, true)
			return e
		})
	})
}
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	e := s.db.QueryRowContext(ctx, `SELECT known,visited,known-visited,host_count,edge_count,revision,partial FROM meta WHERE id=1`).Scan(&c.Known, &c.Visited, &c.NotVisited, &c.Hosts, &c.Edges, &c.Revision, &c.Partial)
	return c, e
}
func (s *Store) Search(ctx context.Context, q string, after string, limit int) ([]Host, error) {

	q = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(q)), ".")
	if len(q) > 1024 {
		return nil, fmt.Errorf("host query too long")
	}
	if strings.Contains(q, "://") {
		_, host, e := Normalize(q)
		if e != nil {
			return []Host{}, nil
		}
		q = host
	} else {
		if host, _, e := net.SplitHostPort(q); e == nil {
			q = host
		}
		q = strings.Trim(q, "[]")
		if ascii, e := idna.Lookup.ToASCII(q); e == nil {
			q = ascii
		}
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	reader, err := s.protectedReader(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	query := `WITH matches AS MATERIALIZED (
 SELECT h.id,h.name,h.known,h.visited,` + visibleHostConnections + ` AS connections
 FROM hosts h WHERE h.name>=? AND h.name<? AND report_visible_host(h.name)
 ) SELECT id,name,known,visited,connections FROM matches`
	args := []interface{}{q, q + "\uffff"}
	if after != "" {
		count, name, e := s.searchCursor(ctx, reader, after)
		if e != nil {
			return nil, e
		}
		query += " WHERE connections<? OR (connections=? AND name>?)"
		args = append(args, count, count, name)
	}
	query += " ORDER BY connections DESC,name ASC LIMIT ?"
	args = append(args, limit)
	rows, e := reader.QueryContext(ctx, query, args...)

	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Host{}
	for rows.Next() {
		var h Host
		if e = rows.Scan(&h.ID, &h.Name, &h.Known, &h.Visited, &h.Connections); e != nil {
			return nil, e
		}
		h.Cursor = hostCursor(h)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := reader.fence(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *Store) Backfilled(ctx context.Context) (bool, error) {
	var b bool
	e := s.db.QueryRowContext(ctx, "SELECT backfilled FROM meta WHERE id=1").Scan(&b)
	return b, e
}
func (s *Store) FinishBackfill(ctx context.Context) error {
	s.write.Lock()
	defer s.write.Unlock()
	_, e := s.db.ExecContext(ctx, "UPDATE meta SET backfilled=1 WHERE id=1")
	return e
}

type Event struct {
	URL
	Status int
}

// Import coalesces historical receipt/discovery updates in bounded durable
// transactions. An interrupted batch can be replayed without double counting.
func (s *Store) Import(ctx context.Context, events []Event) error {
	for start := 0; start < len(events); start += 2048 {
		end := start + 2048
		if end > len(events) {
			end = len(events)
		}
		filtered := []Event{}
		uris := []string{}
		for _, event := range events[start:end] {
			blocked := false
			for _, uri := range []string{event.URI, event.Origin} {
				if uri == "" {
					continue
				}
				if err := s.policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
					blocked = true
				} else if err != nil {
					return err
				}
			}
			if !blocked {
				filtered = append(filtered, event)
				uris = append(uris, event.URI)
				if event.Origin != "" {
					uris = append(uris, event.Origin)
				}
			}
		}
		if len(filtered) == 0 {
			continue
		}
		if e := s.policy.GuardMany(uris, func() error {
			return s.batch(ctx, func(tx *sql.Tx) error {
				if err := requireLegacyURLWrites(ctx, tx); err != nil {
					return err
				}
				cache := newWriteCache()
				defer cache.close()
				for _, v := range filtered {
					if _, _, e := Normalize(v.URI); e != nil {
						continue
					}
					target, e := recordURL(ctx, tx, v.URI, v.Status >= 100 && v.Status <= 599, cache)
					if e != nil {
						return e
					}
					if v.Origin != "" {
						_, name, e := Normalize(v.Origin)
						if e == nil {
							source, e := hostID(ctx, tx, name, cache)
							if e != nil {
								return e
							}
							if source != target {
								if _, e = execWrite(ctx, tx, "INSERT OR IGNORE INTO edges(source,target) VALUES(?,?)", []*writeCache{cache}, source, target); e != nil {
									return e
								}
							}
						}
					}
				}
				return nil
			})
		}); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) Progress(ctx context.Context, key string) (string, error) {
	var value string
	e := s.db.QueryRowContext(ctx, "SELECT value FROM progress WHERE key=?", key).Scan(&value)
	if e == sql.ErrNoRows {
		return "", nil
	}
	return value, e
}
func (s *Store) Checkpoint(ctx context.Context, key, value string) error {
	s.write.Lock()
	defer s.write.Unlock()
	_, e := s.db.ExecContext(ctx, "INSERT INTO progress(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return e
}

// Checkpoints publishes related import cursors and coverage in one transaction.
func (s *Store) Checkpoints(ctx context.Context, values map[string]string) error {
	return s.batch(ctx, func(tx *sql.Tx) error {
		for key, value := range values {
			if _, err := tx.ExecContext(ctx, "INSERT INTO progress(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value); err != nil {
				return err
			}
		}
		return nil
	})
}
