package report

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"net/url"
)

// Reassessment records are metadata-only generated decision reports. Receipt
// hashes and immutable candidate sets survive result rewrites and graph purges.
type ProtectionReceipt struct {
	ID         string                `json:"id"`
	Location   string                `json:"location,omitempty"`
	Assessment protection.Assessment `json:"assessment"`
}

func (s *Store) EnsureProtectionAnalysis(ctx context.Context) error {
	_, e := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS protection_analysis_jobs(id TEXT PRIMARY KEY,progress TEXT NOT NULL,candidates TEXT NOT NULL); CREATE TABLE IF NOT EXISTS protection_analysis_receipts(job TEXT NOT NULL,id TEXT NOT NULL,location TEXT NOT NULL,assessment TEXT NOT NULL,disposition TEXT NOT NULL,applied INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(job,id)) WITHOUT ROWID;CREATE INDEX IF NOT EXISTS protection_analysis_pending ON protection_analysis_receipts(job,applied);`)
	return e
}
func (s *Store) LoadProtectionAnalysis(ctx context.Context, id string) (json.RawMessage, []string, error) {
	var raw, candidates string
	e := s.db.QueryRowContext(ctx, "select progress,candidates from protection_analysis_jobs where id=?", id).Scan(&raw, &candidates)
	if e != nil {
		return nil, nil, e
	}
	var sites []string
	if e = json.Unmarshal([]byte(candidates), &sites); e != nil {
		return nil, nil, e
	}
	return json.RawMessage(raw), sites, nil
}
func (s *Store) InitProtectionAnalysis(ctx context.Context, id string, progress interface{}, candidates []string) error {
	p, e := json.Marshal(progress)
	if e != nil {
		return e
	}
	c, e := json.Marshal(candidates)
	if e != nil {
		return e
	}
	_, e = s.db.ExecContext(ctx, "insert or ignore into protection_analysis_jobs(id,progress,candidates) values(?,?,?)", id, string(p), string(c))
	return e
}
func (s *Store) CommitProtectionAnalysis(ctx context.Context, id string, progress interface{}, records []ProtectionReceipt) error {
	s.write.Lock()
	defer s.write.Unlock()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	for _, r := range records {
		raw, e := json.Marshal(r.Assessment)
		if e != nil {
			return e
		}
		applied := 0
		if r.Assessment.Disposition == "" {
			applied = 1
			r.Location = ""
		}
		if _, e = tx.ExecContext(ctx, "insert or ignore into protection_analysis_receipts(job,id,location,assessment,disposition,applied) values(?,?,?,?,?,?)", id, r.ID, r.Location, string(raw), r.Assessment.Disposition, applied); e != nil {
			return e
		}
	}
	raw, e := json.Marshal(progress)
	if e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "update protection_analysis_jobs set progress=? where id=?", string(raw), id); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) PendingProtectionAnalysis(ctx context.Context, id string) ([]ProtectionReceipt, error) {
	rows, e := s.db.QueryContext(ctx, "select id,location,assessment from protection_analysis_receipts where job=? and applied=0 order by id limit 64", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []ProtectionReceipt{}
	for rows.Next() {
		var r ProtectionReceipt
		var raw string
		if e = rows.Scan(&r.ID, &r.Location, &raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &r.Assessment); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) AppliedProtectionAnalysis(ctx context.Context, id, key string) error {
	_, e := s.db.ExecContext(ctx, "update protection_analysis_receipts set applied=1 where job=? and id=?", id, key)
	return e
}
func (s *Store) ProtectionAnalysisCounts(ctx context.Context, id string) (map[string]int64, error) {
	out := map[string]int64{}
	rows, e := s.db.QueryContext(ctx, "select disposition,count(*) from protection_analysis_receipts where job=? group by disposition", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var disposition string
		var n int64
		if e = rows.Scan(&disposition, &n); e != nil {
			return nil, e
		}
		out[disposition] = n
		out["records"] += n
	}
	return out, rows.Err()
}
func (s *Store) RelatedProtectionSites(ctx context.Context, raw string, depth, limit int) ([]string, int64, bool, error) {
	host, e := NormalizeHost(raw)
	if e != nil {
		return nil, 0, false, e
	}
	if depth < 0 || depth > 3 || limit < 1 || limit > 10000 {
		return nil, 0, false, fmt.Errorf("review depth must be 0–3 and candidate limit 1–10000")
	}
	if e := s.ensureSiteHosts(ctx); e != nil {
		return nil, 0, false, e
	}
	tx, e := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return nil, 0, false, e
	}
	defer tx.Rollback()
	var revision int64
	var graphPartial bool
	if e = tx.QueryRowContext(ctx, "select revision,partial from meta where id=1").Scan(&revision, &graphPartial); e != nil {
		return nil, 0, false, e
	}
	seen := map[string]bool{site.Key(host): true}
	names := []string{host}
	sites := []string{site.Key(host)}
	partial := graphPartial
	truncated := false
	add := func(name string) {
		canonical := site.Key(name)
		if canonical == "" || seen[canonical] {
			return
		}
		if len(sites) >= limit {
			partial = true
			truncated = true
			return
		}
		seen[canonical] = true
		sites = append(sites, canonical)
		names = append(names, name)
	}
	first, last := 0, 1
	for hop := 0; hop < depth && first < last; hop++ {
		for i := first; i < last; i++ {
			var id int64
			e = tx.QueryRowContext(ctx, "select host from site_hosts where site=? limit 1", sites[i]).Scan(&id)
			if e == sql.ErrNoRows {
				partial = true
				continue
			}
			if e != nil {
				return nil, 0, false, e
			}
			rows, e := tx.QueryContext(ctx, `SELECT h.name FROM hosts h JOIN edges e ON e.target=h.id JOIN site_hosts s ON s.host=e.source WHERE s.site=? UNION SELECT h.name FROM hosts h JOIN edges e ON e.source=h.id JOIN site_hosts s ON s.host=e.target WHERE s.site=? LIMIT ?`, sites[i], sites[i], limit+1)
			if e != nil {
				return nil, 0, false, e
			}
			for rows.Next() {
				var name string
				if e = rows.Scan(&name); e != nil {
					rows.Close()
					return nil, 0, false, e
				}
				add(name)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, 0, false, e
			}
			rows, e = tx.QueryContext(ctx, "select distinct json_extract(r.payload,'$.redirect') from saved_records r JOIN hosts h ON h.name=r.host JOIN site_hosts s ON s.host=h.id where s.site=? and json_extract(r.payload,'$.redirect') is not null limit ?", sites[i], limit+1)
			if e != nil {
				return nil, 0, false, e
			}
			for rows.Next() {
				var raw string
				if e = rows.Scan(&raw); e != nil {
					rows.Close()
					return nil, 0, false, e
				}
				if u, e := url.Parse(raw); e == nil {
					add(u.Hostname())
				}
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, 0, false, e
			}
			rows, e = tx.QueryContext(ctx, "select site from repeated_sites where family != '' and family in (select family from repeated_sites where site=? and family != '') and epoch=(select epoch from repeated_meta where id=1) limit ?", site.Key(names[i]), limit+1)
			if e != nil {
				return nil, 0, false, e
			}
			for rows.Next() {
				var name string
				if e = rows.Scan(&name); e != nil {
					rows.Close()
					return nil, 0, false, e
				}
				add(name)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, 0, false, e
			}
			if truncated {
				return sites, revision, true, nil
			}
		}
		if truncated {
			return sites, revision, true, nil
		}
		first, last = last, len(names)
	}
	return sites, revision, partial, nil
}
