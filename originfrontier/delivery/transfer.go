package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

var _ queue.AtomicDelivery = (*Queue)(nil)

// CommitDelivery collapses a native hop, not the worker interface. Different
// stores, large fan-out and custom queues retain the ordinary durable protocol.
func (q *Queue) CommitDelivery(ctx context.Context, input types.Message, outputs []types.Message, outbox queue.Queue, priority int) (bool, error) {
	var target *Queue
	if outbox != nil {
		var ok bool
		target, ok = outbox.(*Queue)
		if !ok || target == nil || target.hub != q.hub || target.policy != q.policy {
			return false, nil
		}
	}
	if len(outputs) > 0 && target == nil {
		return false, errors.New("delivery outputs require destination")
	}
	if len(outputs) > 16 {
		return false, nil
	}
	started := time.Now()
	defer func() { q.hub.measure("delivery_transfer", time.Since(started)) }()
	clean := make([]types.Message, 0, len(outputs))
	encoded := [][]byte{}
	locations := protection.PayloadURLs(input.Message)
	size := 0
	for _, out := range outputs {
		m, err := target.prepare(out)
		if err != nil {
			return false, err
		}
		if len(out.Message) > 0 && len(m.Message) == 0 {
			continue
		}
		if m.ID == "" {
			return false, errors.New("output delivery identity required")
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return false, err
		}
		size += len(raw)
		if size > 512<<10 {
			return false, nil
		}
		clean = append(clean, m)
		encoded = append(encoded, raw)
		locations = append(locations, protection.PayloadURLs(m.Message)...)
	}
	if q.stopping.Load() || target != nil && target.stopping.Load() {
		return false, ErrClosed
	}
	err := q.policy.GuardMany(locations, func() error {
		return q.hub.update(ctx, func(tx *sql.Tx) (func(), error) {
			if err := q.owned(input); err != nil {
				return nil, err
			}
			for i, m := range clean {
				if err := target.insert(tx, m.ID, encoded[i], priority); err != nil {
					return nil, err
				}
			}
			if _, err := tx.Exec("UPDATE messages SET status=2,payload=NULL,outputs=NULL,updated=? WHERE namespace=? AND id=?", time.Now().Unix(), q.name, input.ID); err != nil {
				return nil, err
			}
			q.hub.record(journalEvent{Kind: "end", Namespace: q.name, ID: input.ID, Status: 2, Updated: time.Now().Unix()})
			delete(q.hub.leases, q.key(input.ID))
			return func() {
				q.signal()
				if target != nil {
					target.signal()
				}
			}, nil
		})
	})
	if err == nil {
		if c := q.hub.controller.Load(); c != nil {
			c.Counter("delivery_atomic_hops", 1)
		}
	}
	return err == nil, err
}

func (q *Queue) insert(tx *sql.Tx, id string, raw []byte, priority int) error {
	var existing int
	err := tx.QueryRow("SELECT status FROM messages WHERE namespace=? AND id=?", q.name, id).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if q.max > 0 {
		var n int
		if err = tx.QueryRow("SELECT pending FROM queue_counts WHERE namespace=?", q.name).Scan(&n); err != nil {
			return err
		}
		if n >= q.max {
			return ErrFull
		}
	}
	now := time.Now().Unix()
	enqueued := time.Now().UnixNano()
	_, err = tx.Exec("INSERT INTO messages(namespace,id,priority,payload,updated,enqueued) VALUES(?,?,?,?,?,?)", q.name, id, priority, raw, now, enqueued)
	if err == nil {
		q.hub.record(journalEvent{Kind: "put", Namespace: q.name, ID: id, Priority: priority, Payload: raw, Updated: now, Enqueued: enqueued})
	}
	return err
}
