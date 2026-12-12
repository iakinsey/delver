package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

type Queue struct {
	hub                      *Hub
	name                     string
	max, attempts            int
	policy                   *protection.Policy
	content                  *queue.ContentPolicy
	channel                  chan types.Message
	wake, stop, done, closed chan struct{}
	started, stopping        atomic.Bool
	failure                  atomic.Pointer[queueFailure]
	failures                 chan error
}

type queueFailure struct{ err error }

var _ queue.Queue = (*Queue)(nil)
var _ queue.OutputStore = (*Queue)(nil)

func (h *Hub) Queue(name string, max, maxAttempts int, policy *protection.Policy) (*Queue, error) {
	if name == "" || maxAttempts < 1 || policy == nil {
		return nil, errors.New("queue name, protection and retry bound required")
	}
	q := &Queue{hub: h, name: name, max: max, attempts: maxAttempts, policy: policy, channel: make(chan types.Message), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}), closed: make(chan struct{}), failures: make(chan error, 1)}
	err := h.query(context.Background(), func(db *sql.DB) error {
		if _, err := db.Exec("INSERT OR IGNORE INTO queue_counts(namespace) VALUES(?)", name); err != nil {
			return err
		}
		if h.queues[name] != nil {
			return errors.New("duplicate journal namespace")
		}
		h.queues[name] = q
		h.refs++
		return nil
	})
	if err != nil {
		return nil, err
	}
	go q.deliver()
	return q, nil
}

type leaseKey struct{ namespace, id string }

func (q *Queue) key(id string) leaseKey { return leaseKey{q.name, id} }
func (q *Queue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
func (q *Queue) Prepare() error { return nil }
func (q *Queue) LastError() string {
	if f := q.failure.Load(); f != nil {
		return f.err.Error()
	}
	return ""
}
func (q *Queue) Failures() <-chan error { return q.failures }
func (q *Queue) fail(err error) {
	q.failure.Store(&queueFailure{err})
	select {
	case q.failures <- err:
	default:
	}
}

func (q *Queue) Start() error {
	if f := q.failure.Load(); f != nil {
		return f.err
	}
	if q.stopping.Load() {
		return ErrClosed
	}
	q.started.Store(true)
	q.signal()
	return nil
}
func (q *Queue) GetChannel() chan types.Message { return q.channel }
func (q *Queue) SetProtection(p *protection.Policy) {
	if p != q.policy {
		panic("delivery policy mismatch")
	}
}
func (q *Queue) SetContentPolicy(p queue.ContentPolicy) { q.content = &p }
func (q *Queue) Stop() error {
	if !q.stopping.CompareAndSwap(false, true) {
		<-q.closed
		return nil
	}
	close(q.stop)
	<-q.done
	last := false
	err := q.hub.query(context.Background(), func(_ *sql.DB) error {
		for key := range q.hub.leases {
			if key.namespace == q.name {
				delete(q.hub.leases, key)
			}
		}
		delete(q.hub.queues, q.name)
		q.hub.refs--
		last = q.hub.refs == 0
		return nil
	})
	if last {
		err = errors.Join(err, q.hub.closeIfUnused())
	}
	close(q.closed)
	return err
}
func (q *Queue) Close() error { return q.Stop() }
func (q *Queue) prepare(m types.Message) (types.Message, error) {
	var err error
	if m.MessageType == types.CompositeAnalysisType {
		if q.content == nil {
			return m, errors.New("analysis queue content policy required")
		}
		p := q.content
		m, err = content.Message(m, p.Repeated, q.policy, p.Retain, p.BodyFields...)
		if err != nil {
			return m, err
		}
		if err = content.EnforceMessage(m, q.policy, p.CrawlID, p.RunID, p.PurgeDepth); err != nil {
			return m, err
		}
	}
	m.Message, err = q.policy.SanitizePayload(m.Message)
	return m, err
}
func (q *Queue) Put(m types.Message, priority int) error {
	return q.PutContext(context.Background(), m, priority)
}
func (q *Queue) PutContext(ctx context.Context, m types.Message, priority int) error {
	if m.ID == "" {
		return errors.New("delivery identity required")
	}
	if q.stopping.Load() {
		return ErrClosed
	}
	var err error
	hadBody := len(m.Message) > 0
	m, err = q.prepare(m)
	if err != nil {
		return err
	}
	if hadBody && len(m.Message) == 0 {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return q.policy.GuardPayload(m.Message, func() error {
		return q.hub.update(ctx, func(tx *sql.Tx) (func(), error) {
			err := q.insert(tx, m.ID, raw, priority)
			return q.signal, err
		})
	})
}
func (q *Queue) claim() (types.Message, error) {
	if f := q.failure.Load(); f != nil {
		return types.Message{}, f.err
	}
	var selected types.Message
	err := q.hub.query(context.Background(), func(db *sql.DB) error {
		priority, sequence := -int(^uint(0)>>1)-1, int64(0)
		for {
			rows, err := db.Query("SELECT id,payload,priority,seq FROM messages WHERE namespace=? AND status=0 AND (priority>? OR (priority=? AND seq>?)) ORDER BY priority,seq LIMIT 128", q.name, priority, priority, sequence)
			if err != nil {
				return err
			}
			n := 0
			for rows.Next() {
				var id string
				var raw []byte
				if err = rows.Scan(&id, &raw, &priority, &sequence); err != nil {
					rows.Close()
					return err
				}
				n++
				if q.hub.leases[q.key(id)] != "" {
					continue
				}
				if err = json.Unmarshal(raw, &selected); err != nil {
					rows.Close()
					return err
				}
				selected.DeliveryID = string(types.NewV4())
				q.hub.leases[q.key(id)] = selected.DeliveryID
				rows.Close()
				return nil
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			if n < 128 {
				return nil
			}
		}
	})
	return selected, err
}
func (q *Queue) deliver() {
	defer close(q.done)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-q.stop:
			return
		case <-q.wake:
		case <-tick.C:
		}
		if !q.started.Load() {
			continue
		}
		m, err := q.claim()
		if err != nil {
			q.fail(err)
			return
		}
		if m.ID == "" {
			continue
		}
		if err = q.policy.CheckPayload(m.Message); err != nil {
			if errors.Is(err, protection.ErrBlocked) {
				if err = q.EndTransaction(m, true); err != nil {
					q.fail(err)
					return
				}
			} else {
				q.fail(err)
				return
			}
			continue
		}
		select {
		case q.channel <- m:
			q.signal()
		case <-q.stop:
			return
		}
	}
}
func (q *Queue) owned(m types.Message) error {
	if q.hub.leases[q.key(m.ID)] != m.DeliveryID || m.DeliveryID == "" {
		return ErrStale
	}
	return nil
}
func (q *Queue) EndTransaction(m types.Message, success bool) error {
	return q.hub.update(context.Background(), func(tx *sql.Tx) (func(), error) {
		if err := q.owned(m); err != nil {
			return nil, err
		}
		var err error
		if success {
			_, err = tx.Exec("UPDATE messages SET status=2,payload=NULL,outputs=NULL,updated=? WHERE namespace=? AND id=?", time.Now().Unix(), q.name, m.ID)
		} else {
			var raw []byte
			if err = tx.QueryRow("SELECT payload FROM messages WHERE namespace=? AND id=?", q.name, m.ID).Scan(&raw); err != nil {
				return nil, err
			}
			var original types.Message
			if err = json.Unmarshal(raw, &original); err != nil {
				return nil, err
			}
			if err := q.policy.CheckPayload(original.Message); errors.Is(err, protection.ErrBlocked) {
				if _, err = tx.Exec("UPDATE messages SET status=2,payload=NULL,outputs=NULL,updated=? WHERE namespace=? AND id=?", time.Now().Unix(), q.name, m.ID); err != nil {
					return nil, err
				}
				q.hub.record(journalEvent{Kind: "end", Namespace: q.name, ID: m.ID, Status: 2, Updated: time.Now().Unix()})
				delete(q.hub.leases, q.key(m.ID))
				return q.signal, nil
			} else if err != nil {
				return nil, err
			}
			original.Attempts++
			original.LastError = "delivery failed"
			raw, err = json.Marshal(original)
			if err != nil {
				return nil, err
			}
			status := 0
			if original.Attempts >= q.attempts {
				status = 1
			}
			_, err = tx.Exec("UPDATE messages SET status=?,payload=?,updated=?,enqueued=? WHERE namespace=? AND id=?", status, raw, time.Now().Unix(), time.Now().UnixNano(), q.name, m.ID)
		}
		if err != nil {
			return nil, err
		}
		if q.hub.journal != nil {
			var status int
			var payload, outputs []byte
			var updated, enqueued int64
			if err := tx.QueryRow("SELECT status,payload,outputs,updated,enqueued FROM messages WHERE namespace=? AND id=?", q.name, m.ID).Scan(&status, &payload, &outputs, &updated, &enqueued); err != nil {
				return nil, err
			}
			q.hub.record(journalEvent{Kind: "end", Namespace: q.name, ID: m.ID, Status: status, Payload: payload, Outputs: outputs, Updated: updated, Enqueued: enqueued})
		}
		delete(q.hub.leases, q.key(m.ID)) // owner cannot process a read until commit; hub restores this on rollback
		return q.signal, nil
	})
}
func (q *Queue) LoadOutputs(m types.Message) ([]types.Message, bool, error) {
	if f := q.failure.Load(); f != nil {
		return nil, false, f.err
	}
	var outputs []types.Message
	var saved bool
	err := q.hub.query(context.Background(), func(db *sql.DB) error {
		if err := q.owned(m); err != nil {
			return err
		}
		var raw []byte
		if err := db.QueryRow("SELECT outputs FROM messages WHERE namespace=? AND id=?", q.name, m.ID).Scan(&raw); err != nil {
			return err
		}
		saved = raw != nil
		if !saved {
			return nil
		}
		return json.Unmarshal(raw, &outputs)
	})
	return outputs, saved, err
}
func (q *Queue) SaveOutputs(m types.Message, outputs []types.Message) error {
	clean := make([]types.Message, 0, len(outputs))
	locations := protection.PayloadURLs(m.Message)
	for _, out := range outputs {
		p, err := q.prepare(out)
		if err != nil {
			return err
		}
		if len(out.Message) > 0 && len(p.Message) == 0 {
			continue
		}
		locations = append(locations, protection.PayloadURLs(p.Message)...)
		clean = append(clean, p)
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	return q.policy.GuardMany(locations, func() error {
		return q.hub.update(context.Background(), func(tx *sql.Tx) (func(), error) {
			if err := q.owned(m); err != nil {
				return nil, err
			}
			_, err := tx.Exec("UPDATE messages SET outputs=?,updated=? WHERE namespace=? AND id=?", raw, time.Now().Unix(), q.name, m.ID)
			if err == nil {
				q.hub.record(journalEvent{Kind: "save", Namespace: q.name, ID: m.ID, Outputs: raw, Updated: time.Now().Unix()})
			}
			return nil, err
		})
	})
}
func (q *Queue) Counts() (map[string]int64, error) {
	counts := map[string]int64{"pending": 0, "leased": 0, "failed": 0}
	var countsPending, countsFailed, countsCompleted int64
	err := q.hub.query(context.Background(), func(db *sql.DB) error {
		if err := db.QueryRow("SELECT pending,failed,completed FROM queue_counts WHERE namespace=?", q.name).Scan(&countsPending, &countsFailed, &countsCompleted); err != nil {
			return err
		}
		counts["pending"], counts["failed"], counts["completed"] = countsPending, countsFailed, countsCompleted
		for key := range q.hub.leases {
			if key.namespace == q.name {
				counts["leased"]++
			}
		}
		counts["pending"] -= counts["leased"]
		return nil
	})
	return counts, err
}
func (q *Queue) Len() int64 {
	c, err := q.Counts()
	if err != nil {
		return -1
	}
	return c["pending"] + c["leased"]
}
func (q *Queue) PurgeMatching(context.Context, func(string) bool) error {
	return fmt.Errorf("experimental delivery journal lacks complete physical cleanup; external crawling prohibited")
}
func (q *Queue) VerifyNoMatches(context.Context, func(string) bool) error {
	return errors.New("experimental journal cleanup unavailable")
}

func (q *Queue) Performance() map[string]int64 {
	values := map[string]int64{"journal_commits": q.hub.Commits()}
	if j := q.hub.journal; j != nil {
		values["journal_syncs"] = j.syncs.Load()
		values["journal_bytes"] = j.bytes.Load()
	}
	return values
}

func (q *Queue) SetFlow(c *flow.Controller) { q.hub.controller.Store(c) }
