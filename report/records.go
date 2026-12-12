package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// SavedRecord contains response metadata only. Bodies, cookies and arbitrary
// response headers are deliberately not copied into the search index.
type SavedRecord struct {
	Key         string `json:"key"`
	RunID       string `json:"run_id,omitempty"`
	URI         string `json:"uri"`
	Host        string `json:"host"`
	Timestamp   int64  `json:"timestamp"`
	Status      int    `json:"http_status"`
	Outcome     string `json:"outcome"`
	Title       string `json:"title,omitempty"`
	Error       string `json:"error,omitempty"`
	Redirect    string `json:"redirect,omitempty"`
	Duration    int64  `json:"duration_ms,omitempty"`
	Received    int64  `json:"bytes_received,omitempty"`
	Stored      int64  `json:"bytes_stored,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Language    string `json:"language,omitempty"`
}

func clipped(s string, n int) string {
	count := 0
	for index := range s {
		if count == n {
			return strings.Clone(s[:index])
		}
		count++
	}
	return s
}
func RecordFromAnalysis(id string, c message.CompositeAnalysis) SavedRecord {
	if len(c.URI) > 8192 || len(c.EffectiveURI) > 8192 || c.HTTPCode < 0 || c.HTTPCode > 599 || c.HTTPCode > 0 && c.HTTPCode < 100 {
		return SavedRecord{}
	}
	uri, host, _ := Normalize(c.URI)
	var identity string
	if c.RequestID != "" || c.StoreKey != "" {
		identity = fmt.Sprintf("%s:%s:%s:%d:%d:%d", c.RequestID, c.StoreKey, c.URI, c.Timestamp, c.QueuedAt, c.Attempt)
	} else if id != "" {
		// Legacy sources may reuse a line position after replacement. Keep the
		// record's identity too, so a different attempt cannot collide with it.
		identity = fmt.Sprintf("%s:%s:%d:%d:%d:%d", id, c.URI, c.Timestamp, c.HTTPCode, c.Attempt, c.QueuedAt)
	} else {
		identity = fmt.Sprintf("legacy:%s:%d:%d:%d:%d", c.URI, c.Timestamp, c.HTTPCode, c.Attempt, c.QueuedAt)
	}

	sum := sha256.Sum256([]byte(identity))
	r := SavedRecord{Key: hex.EncodeToString(sum[:]), URI: uri, Host: host, Timestamp: c.Timestamp, Status: c.HTTPCode, Outcome: "failed", Error: clipped(c.Error, 1000), Duration: c.ElapsedTimeMs, Received: c.BytesReceived, Stored: c.BytesStored}
	if c.Success && c.HTTPCode >= 200 && c.HTTPCode < 400 {
		r.Outcome = "success"
	}
	if title, ok := c.Features["title"].(string); ok {
		r.Title = title
	} else {
		c.LoadPermissive("title", &r.Title)
	}
	r.Title = clipped(r.Title, 500)
	var language struct {
		Name string `json:"name"`
	}
	if c.LoadPermissive("language", &language) {
		r.Language = clipped(language.Name, 100)
	}
	if c.EffectiveURI != "" && c.EffectiveURI != c.URI {
		r.Redirect = c.EffectiveURI
	}
	for key, v := range c.Header {
		if strings.EqualFold(key, "Content-Type") && len(v) > 0 {
			r.ContentType = clipped(strings.TrimSpace(strings.Split(v[0], ";")[0]), 200)
		}
	}
	return r
}
func (s *Store) ensureRecords() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS records_schema(version INTEGER NOT NULL);INSERT INTO records_schema SELECT 1 WHERE NOT EXISTS(SELECT 1 FROM records_schema);
 CREATE TABLE IF NOT EXISTS saved_records(id INTEGER PRIMARY KEY,key TEXT NOT NULL UNIQUE,host TEXT NOT NULL,uri TEXT NOT NULL,ts INTEGER NOT NULL,status INTEGER NOT NULL,outcome TEXT NOT NULL,payload TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS records_time ON saved_records(ts DESC,key DESC);
 CREATE INDEX IF NOT EXISTS records_host_time ON saved_records(host,ts DESC,key DESC);
 CREATE INDEX IF NOT EXISTS records_uri ON saved_records(uri);
 CREATE INDEX IF NOT EXISTS records_status_time ON saved_records(status,ts DESC,key DESC);
 CREATE INDEX IF NOT EXISTS records_outcome_time ON saved_records(outcome,ts DESC,key DESC);
 CREATE VIRTUAL TABLE IF NOT EXISTS records_text USING fts4(title,error,tokenize=unicode61);
 CREATE TRIGGER IF NOT EXISTS records_removed AFTER DELETE ON saved_records BEGIN DELETE FROM records_text WHERE docid=OLD.id; END;`)
	if err != nil {
		return err
	}
	var version int
	if err = s.db.QueryRow("SELECT version FROM records_schema").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return fmt.Errorf("unsupported saved-record schema version %d", version)
	}
	return nil
}
func (s *Store) insertRecord(ctx context.Context, tx *sql.Tx, r SavedRecord, caches ...*writeCache) error {
	if r.Key == "" || r.Host == "" {
		return nil
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	clean, err := s.policy.SanitizePayload(raw)
	if err != nil {
		return err
	}
	if clean == nil {
		return nil
	}
	if !bytes.Equal(raw, clean) {
		if err = json.Unmarshal(clean, &r); err != nil {
			return err
		}
	}
	payload := clean
	result, err := execWrite(ctx, tx, `INSERT OR IGNORE INTO saved_records(key,host,uri,ts,status,outcome,payload) VALUES(?,?,?,?,?,?,?)`, caches, r.Key, r.Host, r.URI, r.Timestamp, r.Status, r.Outcome, string(payload))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	_, err = execWrite(ctx, tx, `INSERT INTO records_text(docid,title,error) VALUES(?,?,?)`, caches, id, r.Title, r.Error)
	return err
}

// RecordDiscovery shares the existing discovery transaction, including its
// protection fence, instead of introducing a second writer or event pipeline.
func (s *Store) RecordDiscovery(ctx context.Context, id string, c message.CompositeAnalysis, urls []URL) error {
	r := RecordFromAnalysis(id, c)
	if r.Key == "" {
		return s.Discover(ctx, urls)
	}
	return s.discover(ctx, urls, &r)
}
func (s *Store) ImportRecords(ctx context.Context, records []SavedRecord) error {
	for start := 0; start < len(records); start += 128 {
		end := min(start+128, len(records))
		batch := []SavedRecord{}
		uris := []string{}
		for _, r := range records[start:end] {
			blocked := false
			for _, uri := range []string{r.URI, r.Redirect} {
				if uri == "" {
					continue
				}
				if err := s.policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
					blocked = true
				} else if err != nil {
					return err
				}
			}
			if blocked {
				continue
			}
			batch = append(batch, r)
			uris = append(uris, r.URI)
			if r.Redirect != "" {
				uris = append(uris, r.Redirect)
			}
		}
		if err := s.policy.GuardMany(uris, func() error {
			return s.batch(ctx, func(tx *sql.Tx) error {
				cache := newWriteCache()
				defer cache.close()
				for _, r := range batch {
					if err := s.insertRecord(ctx, tx, r, cache); err != nil {
						return err
					}
				}
				return nil
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

type RecordQuery struct {
	Host      string `json:"host"`
	Prefix    string `json:"url_prefix"`
	Text      string `json:"text"`
	Outcome   string `json:"outcome"`
	Status    int    `json:"http_status"`
	From      int64  `json:"from"`
	To        int64  `json:"to"`
	Limit     int    `json:"limit"`
	After     string `json:"after"`
	AfterTime int64  `json:"-"`
	AfterKey  string `json:"-"`
	EqualKey  bool   `json:"-"`
}

func (q *RecordQuery) Validate() error {
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 200 {
		return fmt.Errorf("record limit must be 1–200")
	}
	if len(q.Host) > 1024 || len(q.Prefix) > 8192 || len(q.Text) > 1024 {
		return fmt.Errorf("search value too long")
	}
	if q.Host != "" {
		h, err := NormalizeHost(q.Host)
		if err != nil {
			return err
		}
		q.Host = h
	}
	if q.Prefix != "" {
		u, err := url.Parse(q.Prefix)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("HTTP(S) URL prefix required")
		}
		normalized, _, err := Normalize(q.Prefix)
		if err != nil {
			return fmt.Errorf("HTTP(S) URL prefix required")
		}
		q.Prefix = normalized
	}
	if q.Outcome != "" && q.Outcome != "success" && q.Outcome != "failed" {
		return fmt.Errorf("invalid outcome")
	}
	if q.Status != 0 && (q.Status < 100 || q.Status > 599) {
		return fmt.Errorf("HTTP status must be 100–599")
	}
	if q.From < 0 || q.To < 0 || q.To > 0 && q.From > q.To {
		return fmt.Errorf("invalid time range")
	}
	return nil
}
func (s *Store) Records(ctx context.Context, q RecordQuery) ([]SavedRecord, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	reader, err := s.protectedReader(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return s.recordsWithReader(ctx, q, reader)
}
func (s *Store) recordsWithReader(ctx context.Context, q RecordQuery, reader *protectedReader) ([]SavedRecord, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	where := []string{"report_visible_payload(payload)"}
	args := []interface{}{}
	add := func(clause string, values ...interface{}) {
		where = append(where, clause)
		args = append(args, values...)
	}
	if q.Host != "" {
		add("host=?", q.Host)
	}
	if q.Prefix != "" {
		add("uri>=? AND uri<?", q.Prefix, q.Prefix+"\U0010ffff")
	}
	if q.Outcome != "" {
		add("outcome=?", q.Outcome)
	}
	if q.Status > 0 {
		add("status=?", q.Status)
	}
	if q.From > 0 {
		add("ts>=?", q.From)
	}
	if q.To > 0 {
		add("ts<=?", q.To)
	}
	if q.AfterKey != "" {
		op := "<"
		if q.EqualKey {
			op = "<="
		}
		add("(ts<? OR (ts=? AND key"+op+"?))", q.AfterTime, q.AfterTime, q.AfterKey)
	}
	if q.Text != "" {
		words := strings.FieldsFunc(q.Text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
		if len(words) == 0 {
			return []SavedRecord{}, nil
		}
		terms := []string{}
		for _, w := range words {
			terms = append(terms, "\""+w+"\"")
		}
		add("id IN (SELECT docid FROM records_text WHERE records_text MATCH ?)", strings.Join(terms, " AND "))
	}
	args = append(args, q.Limit+1)
	rows, err := reader.QueryContext(ctx, "SELECT payload FROM saved_records WHERE "+strings.Join(where, " AND ")+" ORDER BY ts DESC,key DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SavedRecord{}
	for rows.Next() {
		var payload string
		var r SavedRecord
		if err = rows.Scan(&payload); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(payload), &r); err != nil {
			return nil, err
		}
		if s.policy.Check(r.URI) == nil && (r.Redirect == "" || s.policy.Check(r.Redirect) == nil) {
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := reader.fence(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *Store) purgeRecords(ctx context.Context, match func(string) bool) error {
	if err := s.purgeContentRetention(ctx, match); err != nil {
		return err
	}
	var after int64
	for {
		rows, err := s.db.QueryContext(ctx, "SELECT id,payload FROM saved_records WHERE id>? ORDER BY id LIMIT 128", after)
		if err != nil {
			return err
		}
		ids := []int64{}
		n := 0
		for rows.Next() {
			var payload string
			var r SavedRecord
			if err = rows.Scan(&after, &payload); err != nil {
				rows.Close()
				return err
			}
			n++
			if err = json.Unmarshal([]byte(payload), &r); err != nil {
				rows.Close()
				return err
			}
			_, changed, sanitizeErr := protection.SanitizeJSON([]byte(payload), match)
			if sanitizeErr != nil {
				rows.Close()
				return sanitizeErr
			}
			if changed || match(r.URI) || r.Redirect != "" && match(r.Redirect) {
				ids = append(ids, after)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			if err = s.batch(ctx, func(tx *sql.Tx) error {
				for _, id := range ids {
					if _, e := tx.ExecContext(ctx, "DELETE FROM saved_records WHERE id=?", id); e != nil {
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

func NormalizeHost(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	_, host, err := Normalize(raw)
	return host, err
}
