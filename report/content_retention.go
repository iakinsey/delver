package report

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

// The comparison ledger stores no plaintext. Checkpoints and receipts commit
// together; interrupted preparation resumes at the first uncommitted record.
func (s *Store) EnsureContentRetention(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS content_retention_jobs(id TEXT PRIMARY KEY,progress TEXT NOT NULL); CREATE TABLE IF NOT EXISTS content_retention_sources(job TEXT NOT NULL,source TEXT NOT NULL,payload TEXT NOT NULL,PRIMARY KEY(job,source)) WITHOUT ROWID; CREATE TABLE IF NOT EXISTS content_retention_receipts(job TEXT NOT NULL,source TEXT NOT NULL,position INTEGER NOT NULL,uri TEXT NOT NULL,effective_uri TEXT NOT NULL,proof TEXT NOT NULL,PRIMARY KEY(job,source,position)) WITHOUT ROWID;`)
	return err
}
func (s *Store) LoadContentRetention(ctx context.Context, id string) (json.RawMessage, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT progress FROM content_retention_jobs WHERE id=?", id).Scan(&raw)
	return json.RawMessage(raw), err
}

type ContentReceipt struct {
	Source   string
	Position int64
	Proof    content.Comparison
}

func (s *Store) CommitContentRetention(ctx context.Context, id string, progress interface{}, receipts []ContentReceipt, sources ...ContentSource) error {
	if len(receipts) > 128 {
		return fmt.Errorf("content comparison batch exceeds 128 records")
	}
	locations := []string{}
	for _, r := range receipts {
		if r.Proof.Evidence == nil {
			return fmt.Errorf("comparison evidence missing")
		}
		var profile repetition.StoredProfile
		if err := json.Unmarshal(r.Proof.Evidence.Repeated, &profile); err != nil {
			return err
		}
		locations = append(locations, profile.URI, profile.EffectiveURI)
	}
	return s.policy.GuardMany(locations, func() error {
		s.write.Lock()
		defer s.write.Unlock()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, r := range receipts {
			var profile repetition.StoredProfile
			if err = json.Unmarshal(r.Proof.Evidence.Repeated, &profile); err != nil {
				return err
			}
			raw, e := json.Marshal(r.Proof)
			if e != nil {
				return e
			}
			var previous string
			e = tx.QueryRowContext(ctx, "SELECT proof FROM content_retention_receipts WHERE job=? AND source=? AND position=?", id, r.Source, r.Position).Scan(&previous)
			if e == nil && previous != string(raw) {
				return fmt.Errorf("content comparison replay changed")
			}
			if e != nil && e != sql.ErrNoRows {
				return e
			}
			if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO content_retention_receipts(job,source,position,uri,effective_uri,proof) VALUES(?,?,?,?,?,?)", id, r.Source, r.Position, profile.URI, profile.EffectiveURI, string(raw)); err != nil {
				return err
			}
		}
		for _, source := range sources {
			encoded, e := json.Marshal(source)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "INSERT INTO content_retention_sources(job,source,payload) VALUES(?,?,?) ON CONFLICT(job,source) DO UPDATE SET payload=excluded.payload", id, source.Source, string(encoded)); e != nil {
				return e
			}
		}
		raw, err := json.Marshal(progress)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO content_retention_jobs(id,progress) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET progress=excluded.progress", id, string(raw)); err != nil {
			return err
		}
		return tx.Commit()
	})
}
func (s *Store) ContentRetentionReceipt(ctx context.Context, id, source string, position int64) (content.Comparison, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT proof FROM content_retention_receipts WHERE job=? AND source=? AND position=?", id, source, position).Scan(&raw)
	var proof content.Comparison
	if err == nil {
		err = json.Unmarshal([]byte(raw), &proof)
	}
	return proof, err
}
func (s *Store) purgeContentRetention(ctx context.Context, match func(string) bool) error {
	// Older ledgers may not have this additive table.
	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='content_retention_receipts' AND type='table'").Scan(&exists); err != nil || exists == 0 {
		return err
	}
	var job, source string
	var position int64 = -1
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT job,source,position,uri,effective_uri FROM content_retention_receipts WHERE (job,source,position)>(?,?,?) ORDER BY job,source,position LIMIT 128`, job, source, position)
		if err != nil {
			return err
		}
		type key struct {
			job, source string
			position    int64
		}
		found := []key{}
		n := 0
		for rows.Next() {
			var uri, effective string
			if err = rows.Scan(&job, &source, &position, &uri, &effective); err != nil {
				rows.Close()
				return err
			}
			n++
			if match(uri) || effective != "" && match(effective) {
				found = append(found, key{job, source, position})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(found) > 0 {
			if err = s.batch(ctx, func(tx *sql.Tx) error {
				for _, k := range found {
					if _, e := tx.ExecContext(ctx, "DELETE FROM content_retention_receipts WHERE job=? AND source=? AND position=?", k.job, k.source, k.position); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM content_retention_jobs WHERE id=?", k.job); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM content_retention_sources WHERE job=?", k.job); e != nil {
						return e
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		protection.CleanupScanned(ctx, int64(n))
		if n < 128 {
			return nil
		}
	}
}

type ContentSource struct {
	Source       string `json:"source"`
	Kind         string `json:"kind"`
	Identity     string `json:"identity"`
	Bytes        int64  `json:"bytes"`
	Observations int64  `json:"observations"`
	Removed      bool   `json:"removed"`
	After        string `json:"after,omitempty"`
}

func (s *Store) ContentSources(ctx context.Context, id, after string) ([]ContentSource, error) {
	rows, e := s.db.QueryContext(ctx, "SELECT payload FROM content_retention_sources WHERE job=? AND source>? ORDER BY source LIMIT 128", id, after)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []ContentSource{}
	for rows.Next() {
		var raw string
		var source ContentSource
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &source); e != nil {
			return nil, e
		}
		out = append(out, source)
	}
	return out, rows.Err()
}
func (s *Store) ContentSource(ctx context.Context, id, path string) (ContentSource, error) {
	var raw string
	e := s.db.QueryRowContext(ctx, "SELECT payload FROM content_retention_sources WHERE job=? AND source=?", id, path).Scan(&raw)
	var source ContentSource
	if e == nil {
		e = json.Unmarshal([]byte(raw), &source)
	}
	return source, e
}
func (s *Store) ContentReceiptPage(ctx context.Context, id, source string, after int64) ([]ContentReceipt, error) {
	rows, e := s.db.QueryContext(ctx, "SELECT position,proof FROM content_retention_receipts WHERE job=? AND source=? AND position>? ORDER BY position LIMIT 128", id, source, after)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []ContentReceipt{}
	for rows.Next() {
		var receipt ContentReceipt
		var raw string
		receipt.Source = source
		if e = rows.Scan(&receipt.Position, &raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &receipt.Proof); e != nil {
			return nil, e
		}
		out = append(out, receipt)
	}
	return out, rows.Err()
}
func (s *Store) ContentReceiptCount(ctx context.Context, id, source string) (int64, error) {
	var count int64
	e := s.db.QueryRowContext(ctx, "SELECT count(*) FROM content_retention_receipts WHERE job=? AND source=?", id, source).Scan(&count)
	return count, e
}
func (s *Store) ContentDestinationCounts(ctx context.Context, job string) (total, complete int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT count(*),COALESCE(SUM(CASE WHEN json_extract(payload,'$.removed')=1 THEN 1 ELSE 0 END),0) FROM content_retention_sources WHERE job=?`, job).Scan(&total, &complete)
	return
}
