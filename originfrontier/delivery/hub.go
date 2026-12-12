// Package delivery is an isolated synchronous queue experiment. Queue interfaces
// and messages are unchanged; independent callers share durable WAL commits.
// No application mutex owns queue state: one command processor owns the database
// and delivery ownership. This is not registered in the production executable.
package delivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const deliverySchema = `CREATE TABLE IF NOT EXISTS format(version INTEGER NOT NULL);
 INSERT INTO format SELECT 2 WHERE NOT EXISTS(SELECT 1 FROM format);
 CREATE TABLE IF NOT EXISTS messages(
 namespace TEXT NOT NULL,id TEXT NOT NULL,seq INTEGER PRIMARY KEY AUTOINCREMENT,
 priority INTEGER NOT NULL,status INTEGER NOT NULL DEFAULT 0,
 payload BLOB,outputs BLOB,updated INTEGER NOT NULL,enqueued INTEGER NOT NULL DEFAULT 0,
 UNIQUE(namespace,id));
 CREATE INDEX IF NOT EXISTS pending_age ON messages(namespace,status,enqueued);
 CREATE INDEX IF NOT EXISTS pending_order ON messages(namespace,status,priority,seq);
 CREATE INDEX IF NOT EXISTS expired_receipts ON messages(status,updated,seq);
 CREATE TABLE IF NOT EXISTS queue_counts(namespace TEXT PRIMARY KEY,pending INTEGER NOT NULL DEFAULT 0,failed INTEGER NOT NULL DEFAULT 0,completed INTEGER NOT NULL DEFAULT 0);
 CREATE TRIGGER IF NOT EXISTS message_insert AFTER INSERT ON messages BEGIN
 UPDATE queue_counts SET pending=pending+(NEW.status=0),failed=failed+(NEW.status=1),completed=completed+(NEW.status=2) WHERE namespace=NEW.namespace; END;
 CREATE TRIGGER IF NOT EXISTS message_status AFTER UPDATE OF status ON messages BEGIN
 UPDATE queue_counts SET pending=pending+(NEW.status=0)-(OLD.status=0),failed=failed+(NEW.status=1)-(OLD.status=1),completed=completed+(NEW.status=2)-(OLD.status=2) WHERE namespace=NEW.namespace; END;
 CREATE TRIGGER IF NOT EXISTS message_delete AFTER DELETE ON messages BEGIN
 UPDATE queue_counts SET pending=pending-(OLD.status=0),failed=failed-(OLD.status=1),completed=completed-(OLD.status=2) WHERE namespace=OLD.namespace; END;`

var ErrClosed = errors.New("delivery journal closed")
var ErrFull = errors.New("delivery queue capacity reached")
var ErrStale = errors.New("stale delivery ownership")

type command struct {
	ctx      context.Context
	write    func(*sql.Tx) (func(), error)
	read     func(*sql.DB) error
	done     chan error
	close    bool
	ifUnused bool
}

type Hub struct {
	in         chan command
	done       chan struct{}
	closing    atomic.Bool
	commits    atomic.Int64
	controller atomic.Pointer[flow.Controller]
	failure    atomic.Pointer[queueFailure]
	leases     map[leaseKey]string // accessed only by the owner
	queues     map[string]*Queue   // accessed only by the owner
	refs       int
	journal    *appendJournal
	events     []journalEvent
}

// Open uses the already-declared MIT go-sqlite3 driver and SQLite's complete
// public-domain engine. FULL WAL commits remain synchronous; reads never ACK a
// write. The cache budget belongs to the hub, not each queue.
func Open(path string) (*Hub, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	v := url.Values{}
	v.Set("_journal_mode", "WAL")
	v.Set("_synchronous", "FULL")
	v.Set("_busy_timeout", "5000")
	v.Set("_cache_size", "-16384")
	u.RawQuery = v.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(deliverySchema)
	if err != nil {
		db.Close()
		return nil, err
	}
	var version int
	if err = db.QueryRow("SELECT version FROM format").Scan(&version); err != nil || version != 2 {
		db.Close()
		return nil, fmt.Errorf("unsupported delivery journal version %d: %v", version, err)
	}
	h := &Hub{in: make(chan command, 128), done: make(chan struct{}), leases: map[leaseKey]string{}, queues: map[string]*Queue{}}
	go h.run(db)
	return h, nil
}

func (h *Hub) call(ctx context.Context, c command) error {
	c.ctx = ctx
	c.done = make(chan error, 1)
	if h.closing.Load() {
		return ErrClosed
	}
	select {
	case h.in <- c:
	case <-ctx.Done():
		return ctx.Err()
	case <-h.done:
		return ErrClosed
	}
	// A submitted write retains its protection fence until commit/rollback, even
	// when its caller's context expires while the synchronous commit is in flight.
	select {
	case err := <-c.done:
		return err
	case <-h.done:
		return ErrClosed
	}
}
func (h *Hub) update(ctx context.Context, f func(*sql.Tx) (func(), error)) error {
	if f := h.failure.Load(); f != nil {
		return f.err
	}
	return h.call(ctx, command{write: f})
}
func (h *Hub) query(ctx context.Context, f func(*sql.DB) error) error {
	return h.call(ctx, command{read: f})
}
func (h *Hub) Commits() int64 { return h.commits.Load() }
func (h *Hub) IsClosed() bool { return h.closing.Load() }
func (h *Hub) Close() error {
	if !h.closing.CompareAndSwap(false, true) {
		<-h.done
		return nil
	}
	c := command{close: true, done: make(chan error, 1)}
	select {
	case h.in <- c:
	case <-h.done:
		return nil
	}
	err := <-c.done
	<-h.done
	return err
}
func (h *Hub) closeIfUnused() error {
	c := command{close: true, ifUnused: true, done: make(chan error, 1)}
	select {
	case h.in <- c:
	case <-h.done:
		return nil
	}
	select {
	case err := <-c.done:
		if h.IsClosed() {
			<-h.done
		}
		return err
	case <-h.done:
		return nil
	}
}
func (h *Hub) run(db *sql.DB) {
	defer close(h.done)
	defer db.Close()
	defer func() {
		if h.journal != nil {
			h.journal.file.Close()
		}
	}()
	var carry *command
	for {
		var first command
		if carry != nil {
			first = *carry
			carry = nil
		} else {
			first = <-h.in
		}
		if first.close {
			if first.ifUnused && h.refs > 0 {
				first.done <- nil
				continue
			}
			h.closing.Store(true)
			first.done <- nil
			return
		}
		pending := []command{first}
	collect:
		for len(pending) < 128 {
			select {
			case c := <-h.in:
				if c.close {
					carry = &c
					break collect
				}
				pending = append(pending, c)
			default:
				break collect
			}
		}
		jobs, reads := []command{}, []command{}
		for _, c := range pending {
			if c.write != nil {
				jobs = append(jobs, c)
			} else {
				reads = append(reads, c)
			}
		}
		// Already-waiting reads may observe the following concurrent writes.
		// They run after the commit, never against tentative state. A read is
		// not a durability barrier that fragments every group into one write.
		if len(jobs) == 0 {
			for _, c := range reads {
				c.done <- c.read(db)
			}
			continue
		}
		if f := h.failure.Load(); f != nil {
			for _, c := range jobs {
				c.done <- f.err
			}
			for _, c := range reads {
				c.done <- c.read(db)
			}
			continue
		}
		commitStarted := time.Now()
		h.events = nil
		tx, err := db.BeginTx(context.Background(), nil)
		leases := make(map[leaseKey]string, len(h.leases))
		for key, token := range h.leases {
			leases[key] = token
		}
		results := make([]error, len(jobs))
		effects := make([]func(), len(jobs))
		if err == nil {
			for i, j := range jobs {
				if results[i] = j.ctx.Err(); results[i] != nil {
					continue
				}
				if _, err = tx.Exec("SAVEPOINT delivery_job"); err != nil {
					break
				}
				eventStart := len(h.events)
				effects[i], results[i] = j.write(tx)
				if results[i] != nil {
					effects[i] = nil
					h.events = h.events[:eventStart]
					if _, err = tx.Exec("ROLLBACK TO delivery_job"); err != nil {
						break
					}
				}
				if _, err = tx.Exec("RELEASE delivery_job"); err != nil {
					break
				}
			}
			if err == nil && h.journal != nil {
				syncStarted := time.Now()
				err = h.journal.append(h.events)
				h.measure("delivery_sync", time.Since(syncStarted))
			}
			if err == nil {
				err = tx.Commit()
				if err == nil {
					h.commits.Add(1)
				}
			} else {
				tx.Rollback()
			}
		}
		if err != nil && tx != nil {
			tx.Rollback()
		}
		if err != nil {
			h.leases = leases
			h.failure.Store(&queueFailure{err})
			for _, q := range h.queues {
				q.fail(err)
			}
		}
		h.measure("delivery_commit", time.Since(commitStarted))
		for i, j := range jobs {
			result := results[i]
			if err != nil {
				result = err
			}
			if result == nil && effects[i] != nil {
				effects[i]()
			}
			j.done <- result
		}
		for _, c := range reads {
			c.done <- c.read(db)
		}
		// Receipt expiry and log checkpoint/reclamation are deliberately not
		// implemented in this ceiling experiment. It must not be promoted to a
		// long-running queue while either namespace can grow without a bound.
	}
}
func (h *Hub) measure(name string, d time.Duration) {
	if c := h.controller.Load(); c != nil {
		c.Measure(name, d)
	}
}
