package report

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

type HostReport struct {
	Host            string                   `json:"host"`
	Found           bool                     `json:"found"`
	Known           int64                    `json:"known"`
	Visited         int64                    `json:"visited"`
	NotVisited      int64                    `json:"not_visited"`
	Incoming        int64                    `json:"incoming"`
	Outgoing        int64                    `json:"outgoing"`
	Connections     int64                    `json:"connections"`
	Revision        int64                    `json:"revision"`
	Partial         bool                     `json:"partial"`
	Attempts        int64                    `json:"attempts"`
	Successes       int64                    `json:"successes"`
	Failures        int64                    `json:"failures"`
	First           *int64                   `json:"first_fetch,omitempty"`
	Last            *int64                   `json:"last_fetch,omitempty"`
	AverageDuration *float64                 `json:"average_duration_ms,omitempty"`
	Received        int64                    `json:"bytes_received"`
	Stored          int64                    `json:"bytes_stored"`
	Statuses        []map[string]interface{} `json:"statuses"`
	ContentTypes    []map[string]interface{} `json:"content_types"`
	Languages       []map[string]interface{} `json:"languages"`
	Titles          []map[string]interface{} `json:"titles"`
	Redirects       []map[string]interface{} `json:"redirects"`
	Records         []SavedRecord            `json:"records"`
	Family          interface{}              `json:"family,omitempty"`
	TrapExcluded    bool                     `json:"trap_excluded"`
	Indexing        interface{}              `json:"indexing,omitempty"`
}

func (s *Store) HostReport(ctx context.Context, raw string) (HostReport, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	name, err := NormalizeHost(raw)
	r := HostReport{Host: name}
	if err != nil {
		return r, err
	}
	if err = s.policy.Check("http://" + name + "/"); err != nil {
		return r, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, "SELECT h.id,h.known,h.visited,"+hostConnections+" FROM hosts h WHERE name=?", name).Scan(&id, &r.Known, &r.Visited, &r.Connections)
	if err != nil && err != sql.ErrNoRows {
		return r, err
	}
	r.Found = err == nil
	r.NotVisited = r.Known - r.Visited
	if r.Found {
		if err = s.db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM edges WHERE target=?),(SELECT count(*) FROM edges WHERE source=?),revision,partial FROM meta WHERE id=1", id, id).Scan(&r.Incoming, &r.Outgoing, &r.Revision, &r.Partial); err != nil {
			return r, err
		}
	}
	var first, last sql.NullInt64
	var duration sql.NullFloat64
	err = s.db.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(outcome='success'),0),coalesce(sum(outcome='failed'),0),min(nullif(ts,0)),max(nullif(ts,0)),avg(nullif(json_extract(payload,'$.duration_ms'),0)),coalesce(sum(json_extract(payload,'$.bytes_received')),0),coalesce(sum(json_extract(payload,'$.bytes_stored')),0) FROM saved_records WHERE host=?`, name).Scan(&r.Attempts, &r.Successes, &r.Failures, &first, &last, &duration, &r.Received, &r.Stored)
	if err != nil {
		return r, err
	}
	if first.Valid {
		r.First = &first.Int64
	}
	if last.Valid {
		r.Last = &last.Int64
	}
	if duration.Valid {
		r.AverageDuration = &duration.Float64
	}
	group := func(expression string) ([]map[string]interface{}, error) {
		rows, e := s.db.QueryContext(ctx, "SELECT "+expression+",count(*) FROM saved_records WHERE host=? AND "+expression+" IS NOT NULL AND "+expression+"!='' GROUP BY "+expression+" ORDER BY count(*) DESC,"+expression+" LIMIT 20", name)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out := []map[string]interface{}{}
		for rows.Next() {
			var value interface{}
			var n int64
			if e = rows.Scan(&value, &n); e != nil {
				return nil, e
			}
			out = append(out, map[string]interface{}{"value": value, "count": n})
		}
		return out, rows.Err()
	}
	for _, entry := range []struct {
		expr   string
		target *[]map[string]interface{}
	}{{"status", &r.Statuses}, {"json_extract(payload,'$.content_type')", &r.ContentTypes}, {"json_extract(payload,'$.language')", &r.Languages}, {"json_extract(payload,'$.title')", &r.Titles}, {"json_extract(payload,'$.redirect')", &r.Redirects}} {
		if *entry.target, err = group(entry.expr); err != nil {
			return r, err
		}
	}
	r.Records, err = s.Records(ctx, RecordQuery{Host: name, Limit: 10})
	if err != nil {
		return r, err
	}
	if len(r.Records) > 10 {
		r.Records = r.Records[:10]
	}
	var payload string
	err = s.db.QueryRowContext(ctx, `SELECT f.payload FROM repeated_sites h JOIN repeated_families f ON h.family=f.id JOIN repeated_meta m ON h.epoch=m.epoch AND f.epoch=m.epoch WHERE h.site=?`, name).Scan(&payload)
	if err == nil {
		if err = json.Unmarshal([]byte(payload), &r.Family); err != nil {
			return r, err
		}
	} else if err != sql.ErrNoRows {
		return r, fmt.Errorf("family inspection: %w", err)
	}
	return r, nil
}
