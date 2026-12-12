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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	name, err := NormalizeHost(raw)
	r := HostReport{Host: name}
	if err != nil {
		return r, err
	}
	if err = s.policy.CheckOrigin("http://" + name + "/"); err != nil {
		return r, err
	}
	reader, err := s.protectedReader(ctx)
	if err != nil {
		return r, err
	}
	defer reader.Close()
	var id int64
	err = reader.QueryRowContext(ctx, "SELECT h.id,h.known,h.visited,"+visibleHostConnections+" FROM hosts h WHERE name=?", name).Scan(&id, &r.Known, &r.Visited, &r.Connections)
	if err != nil && err != sql.ErrNoRows {
		return r, err
	}
	r.Found = err == nil
	r.NotVisited = r.Known - r.Visited
	if r.Found {
		if err = reader.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM edges JOIN hosts h ON h.id=source WHERE target=? AND report_visible_host(h.name)),(SELECT count(*) FROM edges JOIN hosts h ON h.id=target WHERE source=? AND report_visible_host(h.name)),revision,partial FROM meta WHERE id=1", id, id).Scan(&r.Incoming, &r.Outgoing, &r.Revision, &r.Partial); err != nil {
			return r, err
		}
	}
	var first, last sql.NullInt64
	var duration sql.NullFloat64
	// Read and policy-check the host's saved rows once. Repeated table scans
	// otherwise reread payload pages for each distribution on large histories.
	query := `WITH observations AS MATERIALIZED (
 SELECT outcome,ts,status,
 json_extract(payload,'$.duration_ms') AS duration,
 json_extract(payload,'$.bytes_received') AS received,
 json_extract(payload,'$.bytes_stored') AS stored,
 json_extract(payload,'$.content_type') AS content_type,
 json_extract(payload,'$.language') AS language,
 json_extract(payload,'$.title') AS title,
 json_extract(payload,'$.redirect') AS redirect
 FROM saved_records WHERE host=? AND report_visible_uri(uri)
 ) SELECT count(*),coalesce(sum(outcome='success'),0),coalesce(sum(outcome='failed'),0),
 min(nullif(ts,0)),max(nullif(ts,0)),avg(nullif(duration,0)),
 coalesce(sum(received),0),coalesce(sum(stored),0)`
	groups := []struct {
		column string
		target *[]map[string]interface{}
	}{{"status", &r.Statuses}, {"content_type", &r.ContentTypes}, {"language", &r.Languages}, {"title", &r.Titles}, {"redirect", &r.Redirects}}
	encodedGroups := make([]string, len(groups))
	destinations := []interface{}{&r.Attempts, &r.Successes, &r.Failures, &first, &last, &duration, &r.Received, &r.Stored}
	for i, group := range groups {
		query += `,(SELECT json_group_array(json_object('value',value,'count',n)) FROM (
 SELECT ` + group.column + ` AS value,count(*) AS n FROM observations
 WHERE ` + group.column + ` IS NOT NULL AND ` + group.column + `!=''
 GROUP BY ` + group.column + ` HAVING report_visible_text(COALESCE(CAST(` + group.column + ` AS TEXT),''))
 ORDER BY n DESC,` + group.column + ` LIMIT 20))`
		destinations = append(destinations, &encodedGroups[i])
	}
	query += ` FROM observations`
	if err = reader.QueryRowContext(ctx, query, name).Scan(destinations...); err != nil {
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
	for i, group := range groups {
		if err = json.Unmarshal([]byte(encodedGroups[i]), group.target); err != nil {
			return r, fmt.Errorf("host distribution: %w", err)
		}
	}
	r.Records, err = s.recordsWithReader(ctx, RecordQuery{Host: name, Limit: 10}, reader)
	if err != nil {
		return r, err
	}
	if len(r.Records) > 10 {
		r.Records = r.Records[:10]
	}
	var payload string
	err = reader.QueryRowContext(ctx, `SELECT f.payload FROM repeated_sites h JOIN repeated_families f ON h.family=f.id JOIN repeated_meta m ON h.epoch=m.epoch AND f.epoch=m.epoch WHERE h.site=?`, name).Scan(&payload)
	if err == nil && reader.visible(payload) {
		if err = json.Unmarshal([]byte(payload), &r.Family); err != nil {
			return r, err
		}
	} else if err != nil && err != sql.ErrNoRows {
		return r, fmt.Errorf("family inspection: %w", err)
	}
	if err := reader.fence(); err != nil {
		return HostReport{}, err
	}
	return r, nil
}
