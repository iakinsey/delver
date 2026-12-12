package delivery

import (
	"context"
	"database/sql"
	"time"
)

func (q *Queue) Pressure() (map[string]int64, float64, error) {
	counts := map[string]int64{}
	age := float64(0)
	err := q.hub.query(context.Background(), func(db *sql.DB) error {
		var pending, failed, completed int64
		if err := db.QueryRow("SELECT pending,failed,completed FROM queue_counts WHERE namespace=?", q.name).Scan(&pending, &failed, &completed); err != nil {
			return err
		}
		leased := int64(0)
		for key := range q.hub.leases {
			if key.namespace == q.name {
				leased++
			}
		}
		counts["pending"] = pending - leased
		counts["leased"] = leased
		counts["failed"] = failed
		counts["completed"] = completed
		var oldest sql.NullInt64
		if err := db.QueryRow("SELECT MIN(enqueued) FROM messages WHERE namespace=? AND status=0", q.name).Scan(&oldest); err != nil {
			return err
		}
		if oldest.Valid && oldest.Int64 > 0 {
			age = max(0, time.Since(time.Unix(0, oldest.Int64)).Seconds())
		}
		return nil
	})
	return counts, age, err
}
func (q *ShardedQueue) Pressure() (map[string]int64, float64, error) {
	type result struct {
		counts map[string]int64
		age    float64
		err    error
	}
	done := make(chan result, len(q.children))
	for _, child := range q.children {
		go func(c *Queue) { counts, age, err := c.Pressure(); done <- result{counts, age, err} }(child)
	}
	counts := map[string]int64{}
	oldest := float64(0)
	var first error
	for range q.children {
		r := <-done
		if first == nil {
			first = r.err
		}
		for key, n := range r.counts {
			counts[key] += n
		}
		oldest = max(oldest, r.age)
	}
	return counts, oldest, first
}
