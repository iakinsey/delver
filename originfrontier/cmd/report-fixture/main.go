// report-fixture captures a declared, metadata-only report cohort through SQLite
// read transactions. It never fetches destinations or copies changing DB files.
package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/iakinsey/delver/originfrontier/capture"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	_ "github.com/mattn/go-sqlite3"
)

type row struct {
	Kind         string              `json:"kind"`
	ID           int64               `json:"id,omitempty"`
	Name         string              `json:"name,omitempty"`
	Key          []byte              `json:"key,omitempty"`
	Host         int64               `json:"host,omitempty"`
	Responded    int                 `json:"responded,omitempty"`
	Source       int64               `json:"source,omitempty"`
	Target       int64               `json:"target,omitempty"`
	Record       *report.SavedRecord `json:"record,omitempty"`
	PayloadBytes int                 `json:"payload_bytes,omitempty"`
	Meta         map[string]int64    `json:"meta,omitempty"`
	Digest       string              `json:"digest,omitempty"`
	Counts       map[string]int64    `json:"counts,omitempty"`
}

func main() {
	mode := flag.String("mode", "capture", "capture to stdout, restore from stdin, or sanitize a private closed fixture")
	path := flag.String("path", "", "source or new fixture report DB")
	policyPath := flag.String("policy", "", "private current protection DB")
	digest := flag.String("policy-digest", "", "expected protection digest")
	buckets := flag.Int("buckets", 8192, "stratified URL-hash prefixes (power of two, <=65536)")
	perBucket := flag.Int("urls-per-bucket", 128, "maximum actual URLs per prefix")
	records := flag.Int("records", 100000, "maximum newest saved metadata records")
	hotOwners := flag.String("hot-owners", "", "verified captured active ownership JSONL")
	hotOwnersSHA := flag.String("hot-owners-sha256", "", "captured ownership digest")
	hotRecords := flag.String("hot-records", "", "verified captured record JSONL")
	hotRecordsSHA := flag.String("hot-records-sha256", "", "captured records digest")
	timeout := flag.Duration("timeout", 9*time.Minute, "capture/restore deadline")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	if *path == "" || *policyPath == "" || len(*digest) != 64 || *buckets < 1 || *buckets > 65536 || *buckets&(*buckets-1) != 0 || *perBucket < 1 || *perBucket > 4096 || *records < 0 || *records > 1000000 {
		fatal(errors.New("valid path, protection digest, and bounded cohort required"))
	}
	p, err := protection.Open(*policyPath)
	if err != nil {
		fatal(err)
	}
	defer p.Close()
	if p.RecoveryPolicy().Digest != *digest || p.HealthError() != nil {
		fatal(errors.New("current healthy private protection projection required"))
	}
	if *mode == "capture" {
		var hot map[string]bool
		started := time.Now()
		hot, err = readHotKeys(ctx, p, *hotOwners, *hotOwnersSHA, *hotRecords, *hotRecordsSHA)
		if err == nil {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "hot_input", "keys": len(hot), "elapsed_seconds": time.Since(started).Seconds()})
			err = captureCohort(ctx, *path, p, *buckets, *perBucket, *records, hot, os.Stdout)
		}
	} else if *mode == "restore" {
		err = restore(ctx, *path, p, os.Stdin)
	} else if *mode == "sanitize" {
		err = sanitizePrivateFixture(ctx, *path, p)
	} else {
		err = errors.New("unknown mode")
	}
	if err != nil {
		fatal(err)
	}
}

// Refresh an already closed metadata cohort without recapturing production or
// silently changing the sample. The owning process opens and purges the copy.
func sanitizePrivateFixture(ctx context.Context, path string, p *protection.Policy) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resolved, "/var/lib/delver-experiments/") {
		return errors.New("sanitization requires a private closed fixture")
	}
	store, err := report.Open(resolved, false)
	if err != nil {
		return err
	}
	defer store.Close()
	policy := p.RecoveryPolicy()
	fence := p.WriteFence()
	store.SetProtection(p)
	before, err := store.Counts(ctx)
	if err != nil {
		return err
	}
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	if err = store.PurgeMatchingHosts(ctx, matcher.MatchesDomain); err != nil {
		return err
	}
	for _, entry := range policy.Entries {
		if !entry.Domain {
			if err = store.PurgeURL(ctx, entry.Value); err != nil {
				return err
			}
		}
	}
	if err = store.VerifyPurged(ctx, policy.Entries, policy.Targets); err != nil {
		return err
	}
	if err = fence(); err != nil {
		return err
	}
	after, err := store.Counts(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"before": before, "after": after, "protection_digest": policy.Digest, "verified": true})
}
func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
func dbOpen(path string, ro bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	q.Set("_foreign_keys", "on")
	q.Set("_cache_size", "-2048")
	if ro {
		q.Set("mode", "ro")
		q.Set("_query_only", "1")
	} else {
		q.Set("_journal_mode", "WAL")
		q.Set("_synchronous", "FULL")
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}
func hostURL(host string) string {
	if net.ParseIP(host) != nil && strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "http://" + host + "/"
}
func label(text, prefix string) string {
	if text == "" {
		return ""
	}
	h := sha256.Sum256([]byte(text))
	return prefix + hex.EncodeToString(h[:])
}

func captureCohort(ctx context.Context, path string, p *protection.Policy, buckets, perBucket, recordLimit int, hot map[string]bool, out io.Writer) error {
	started := time.Now()
	db, err := dbOpen(path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var known, visited, hosts, edges, revision int64
	if err = tx.QueryRowContext(ctx, "SELECT known,visited,host_count,edge_count,revision FROM meta WHERE id=1").Scan(&known, &visited, &hosts, &edges, &revision); err != nil {
		return err
	}
	if hosts > 1000000 {
		return errors.New("report host cohort exceeds bounded capture limit")
	}
	gz := gzip.NewWriter(out)
	enc := json.NewEncoder(gz)
	hash := sha256.New()
	counts := map[string]int64{}
	emit := func(r row) error {
		raw, e := json.Marshal(r)
		if e != nil {
			return e
		}
		if _, e = hash.Write(append(raw, '\n')); e != nil {
			return e
		}
		counts[r.Kind]++
		return enc.Encode(r)
	}
	if err = emit(row{Kind: "header", Digest: p.RecoveryPolicy().Digest, Meta: map[string]int64{"source_known": known, "source_visited": visited, "source_hosts": hosts, "source_edges": edges, "source_revision": revision, "buckets": int64(buckets), "urls_per_bucket": int64(perBucket), "record_limit": int64(recordLimit), "hot_keys": int64(len(hot))}}); err != nil {
		return err
	}
	blockedKeys, err := reportBlockedKeys(p)
	if err != nil {
		return err
	}
	remainingHot := make(map[string]bool, len(hot))
	for key := range hot {
		remainingHot[key] = false
	}
	allowed := map[int64]string{}
	rows, err := tx.QueryContext(ctx, "SELECT id,name FROM hosts ORDER BY id")
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var name string
		if err = rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		if id < 1 || len(name) > 253 || p.CheckOrigin(hostURL(name)) != nil {
			counts["excluded_hosts"]++
			continue
		}
		allowed[id] = name
		if err = emit(row{Kind: "host", ID: id, Name: name}); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Each range has a disjoint leading-bit prefix. Thousands of separate ranges
	// avoid the unrealistically clustered keys produced by taking the first N rows.
	for bucket := 0; bucket < buckets; bucket++ {
		if bucket > 0 && bucket%128 == 0 {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "url_ranges", "ranges": bucket, "selected": counts["url"], "elapsed_seconds": time.Since(started).Seconds()})
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		var lower, upper [32]byte
		v := bucket * (65536 / buckets)
		lower[0] = byte(v >> 8)
		lower[1] = byte(v)
		query := "SELECT key,host,responded FROM urls WHERE key>=? ORDER BY key LIMIT ?"
		args := []interface{}{lower[:], perBucket}
		if bucket+1 < buckets {
			v = (bucket + 1) * (65536 / buckets)
			upper[0] = byte(v >> 8)
			upper[1] = byte(v)
			query = "SELECT key,host,responded FROM urls WHERE key>=? AND key<? ORDER BY key LIMIT ?"
			args = []interface{}{lower[:], upper[:], perBucket}
		}
		rows, err = tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r row
			r.Kind = "url"
			if err = rows.Scan(&r.Key, &r.Host, &r.Responded); err != nil {
				rows.Close()
				return err
			}
			if len(r.Key) != 32 || r.Responded < 0 || r.Responded > 1 {
				rows.Close()
				return errors.New("invalid source URL receipt")
			}
			if allowed[r.Host] == "" || blockedKeys[string(r.Key)] {
				counts["excluded_urls"]++
				continue
			}
			if _, ok := remainingHot[string(r.Key)]; ok {
				remainingHot[string(r.Key)] = true
			}
			if err = emit(r); err != nil {
				rows.Close()
				return err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}

	hotOrder := make([]string, 0, len(remainingHot))
	for key := range remainingHot {
		hotOrder = append(hotOrder, key)
	}
	sort.Strings(hotOrder)
	hotStmt, err := tx.PrepareContext(ctx, "SELECT key,host,responded FROM urls WHERE key=?")
	if err != nil {
		return err
	}
	defer hotStmt.Close()
	for _, key := range hotOrder {
		if remainingHot[key] {
			counts["hot_already_sampled"]++
			continue
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		r := row{Kind: "url"}
		err = hotStmt.QueryRowContext(ctx, []byte(key)).Scan(&r.Key, &r.Host, &r.Responded)
		if errors.Is(err, sql.ErrNoRows) {
			counts["hot_missing"]++
			continue
		}
		if err != nil {
			return err
		}
		if allowed[r.Host] == "" || blockedKeys[key] {
			counts["hot_excluded"]++
			continue
		}
		if err = emit(r); err != nil {
			return err
		}
		counts["hot_added"]++
	}
	rows, err = tx.QueryContext(ctx, "SELECT source,target FROM edges ORDER BY source,target")
	if err != nil {
		return err
	}
	for rows.Next() {
		var r row
		r.Kind = "edge"
		if err = rows.Scan(&r.Source, &r.Target); err != nil {
			rows.Close()
			return err
		}
		if allowed[r.Source] == "" || allowed[r.Target] == "" {
			counts["excluded_edges"]++
			continue
		}
		if err = emit(r); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, "SELECT id,payload FROM saved_records ORDER BY id DESC LIMIT ?", recordLimit)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var raw string
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		if len(raw) > 64<<10 {
			counts["oversized_records"]++
			continue
		}
		var rec report.SavedRecord
		if err = json.Unmarshal([]byte(raw), &rec); err != nil {
			rows.Close()
			return err
		}
		keyBytes, keyErr := hex.DecodeString(rec.Key)
		uri, host, e := report.Normalize(rec.URI)
		if keyErr != nil || len(keyBytes) != 32 || e != nil || host != rec.Host || sensitiveURL(uri) || p.Check(uri) != nil {
			counts["excluded_records"]++
			continue
		}
		// Labels are pseudonymized, not page bodies. Keep per-record identities,
		// locations, measured values, label cardinality, and approximate payload size.
		rec.URI = uri
		rec.Title = label(rec.Title, "title-")
		rec.Error = label(rec.Error, "error-")
		rec.Redirect = ""
		counts["record_payload_bytes"] += int64(len(raw))
		if err = emit(row{Kind: "record", ID: id, Record: &rec, PayloadBytes: len(raw)}); err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	footer := row{Kind: "footer", Digest: hex.EncodeToString(hash.Sum(nil)), Counts: counts}
	if err = enc.Encode(footer); err != nil {
		return err
	}
	if err = gz.Close(); err != nil {
		return err
	}
	json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"complete": true, "scope": "protected metadata cohort; not a full production clone", "counts": counts, "logical_sha256": footer.Digest, "protection_digest": p.RecoveryPolicy().Digest})
	return nil
}

func restore(ctx context.Context, path string, p *protection.Policy, input io.Reader) error {
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("fixture destination must not exist")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	initial, err := report.Open(path, true)
	if err != nil {
		return err
	}
	if err = initial.Close(); err != nil {
		return err
	}
	db, err := dbOpen(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	// This is a new, isolated offline fixture, not a running report store. A
	// rollback journal avoids repeatedly spilling the bulk construction into a
	// growing WAL. FULL durability remains enabled; report.Open restores the
	// ordinary WAL configuration before any measured application uses the file.
	if _, err = db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		return err
	}
	// Offline construction only; measured applications reopen with their
	// unchanged configured cache. This avoids write-spill amplification while
	// building the same large cohort in either physical ordering.
	if _, err = db.ExecContext(ctx, "PRAGMA cache_size=-65536"); err != nil {
		return err
	}
	blockedKeys, err := reportBlockedKeys(p)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statements := map[string]*sql.Stmt{}
	prepare := func(kind, query string) error {
		stmt, e := tx.PrepareContext(ctx, query)
		if e == nil {
			statements[kind] = stmt
		}
		return e
	}
	for _, v := range [][2]string{
		{"host", "INSERT INTO hosts(id,name) VALUES(?,?)"},
		{"site", "INSERT INTO site_hosts(host,site) VALUES(?,?)"},
		{"url", "INSERT INTO urls(key,host,responded) VALUES(?,?,?)"},
		{"edge", "INSERT INTO edges(source,target) VALUES(?,?)"},
		{"record", "INSERT INTO saved_records(id,key,host,uri,ts,status,outcome,payload) VALUES(?,?,?,?,?,?,?,?)"},
		{"text", "INSERT INTO records_text(docid,title,error) VALUES(?,?,?)"},
	} {
		if err = prepare(v[0], v[1]); err != nil {
			return err
		}
	}
	defer func() {
		for _, stmt := range statements {
			stmt.Close()
		}
	}()
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	hash := sha256.New()
	counts := map[string]int64{}
	visitedByHost := map[int64]int64{}
	var visited int64
	header, footer := false, false
	logicalDigest := ""
	for scanner.Scan() {
		if err = ctx.Err(); err != nil {
			return err
		}
		raw := scanner.Bytes()
		var r row
		if err = json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if footer {
			return errors.New("records after cohort footer")
		}
		if r.Kind == "footer" {
			if !header || r.Digest != hex.EncodeToString(hash.Sum(nil)) {
				return errors.New("cohort logical digest mismatch")
			}
			for _, kind := range []string{"header", "host", "url", "edge", "record"} {
				if r.Counts[kind] != counts[kind] {
					return errors.New("cohort row count mismatch")
				}
			}
			footer = true
			logicalDigest = r.Digest
			continue
		}
		hash.Write(raw)
		hash.Write([]byte{'\n'})
		counts[r.Kind]++
		if counts[r.Kind]%25000 == 0 {
			json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"phase": "restore", "kind": r.Kind, "rows": counts[r.Kind]})
		}
		if !header && r.Kind != "header" {
			return errors.New("cohort header required")
		}
		switch r.Kind {
		case "header":
			if header || r.Digest != p.RecoveryPolicy().Digest {
				return errors.New("cohort protection header mismatch")
			}
			header = true
		case "host":
			if r.ID < 1 || p.CheckOrigin(hostURL(r.Name)) != nil {
				return errors.New("unprotected cohort host")
			}
			if _, err = statements["host"].ExecContext(ctx, r.ID, r.Name); err == nil {
				_, err = statements["site"].ExecContext(ctx, r.ID, site.Key(r.Name))
			}
		case "url":
			if len(r.Key) != 32 || r.Host < 1 || r.Responded < 0 || r.Responded > 1 || blockedKeys[string(r.Key)] {
				return errors.New("invalid cohort URL receipt")
			}
			_, err = statements["url"].ExecContext(ctx, r.Key, r.Host, r.Responded)
			if err == nil && r.Responded == 1 {
				visitedByHost[r.Host]++
				visited++
			}
		case "edge":
			_, err = statements["edge"].ExecContext(ctx, r.Source, r.Target)
		case "record":
			if r.Record == nil || r.ID < 1 || p.Check(r.Record.URI) != nil {
				return errors.New("invalid cohort record")
			}
			rec := r.Record
			uri, host, e := report.Normalize(rec.URI)
			if e != nil || uri != rec.URI || host != rec.Host || !validLabel(rec.Title, "title-") || !validLabel(rec.Error, "error-") {
				return errors.New("invalid or non-pseudonymized cohort record")
			}
			data, e := json.Marshal(rec)
			if e != nil {
				return e
			}
			if r.PayloadBytes < 0 || r.PayloadBytes > 64<<10 {
				return errors.New("invalid cohort payload bound")
			}
			if len(data) < r.PayloadBytes {
				data = append(data, []byte(strings.Repeat(" ", r.PayloadBytes-len(data)))...)
			}
			if _, err = statements["record"].ExecContext(ctx, r.ID, rec.Key, rec.Host, rec.URI, rec.Timestamp, rec.Status, rec.Outcome, string(data)); err == nil {
				_, err = statements["text"].ExecContext(ctx, r.ID, rec.Title, rec.Error)
			}
		default:
			return errors.New("unsupported cohort row")
		}
		if err != nil {
			return err
		}
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if !header || !footer {
		return errors.New("incomplete cohort")
	}
	// URL insertion already maintains known counts. Setting responded on INSERT
	// does not run the ordinary UPDATE trigger, so derive visited counts exactly.
	for host, n := range visitedByHost {
		if _, err = tx.ExecContext(ctx, "UPDATE hosts SET visited=? WHERE id=?", n, host); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE meta SET visited=?,backfilled=1,partial=1 WHERE id=1", visited); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO progress(key,value) VALUES('records_state','ready')"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	json.NewEncoder(os.Stderr).Encode(map[string]interface{}{"closed": true, "counts": counts, "logical_sha256": logicalDigest, "protection_digest": p.RecoveryPolicy().Digest})
	return nil
}

func readHotKeys(ctx context.Context, p *protection.Policy, owners, ownersSHA, records, recordsSHA string) (map[string]bool, error) {
	out := map[string]bool{}
	if owners == "" && records == "" {
		return out, nil
	}
	ids := map[uint64]bool{}
	missing := map[uint64]bool{}
	if err := capture.ReadVerified(ctx, owners, ownersSHA, func(raw []byte) error {
		var r struct{ Row capture.Row }
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Row.ID == 0 || ids[r.Row.ID] {
			return errors.New("invalid hot ownership")
		}
		ids[r.Row.ID] = true
		if r.Row.URL == "" {
			missing[r.Row.ID] = true
		} else {
			uri, _, err := report.Normalize(r.Row.URL)
			if err != nil {
				return err
			}
			if p.Check(uri) == nil {
				h := sha256.Sum256([]byte(uri))
				out[string(h[:])] = false
			}
		}
		if len(ids) > 1000000 {
			return errors.New("hot cohort exceeds bounded ownership limit")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return out, nil
	}
	seen := map[uint64]bool{}
	if err := capture.ReadVerified(ctx, records, recordsSHA, func(raw []byte) error {
		var r capture.Row
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if !missing[r.ID] {
			return nil
		}
		if seen[r.ID] {
			return errors.New("duplicate hot record")
		}
		seen[r.ID] = true
		uri, _, err := report.Normalize(r.URL)
		if err != nil {
			return err
		}
		if p.Check(uri) != nil {
			return nil
		}
		h := sha256.Sum256([]byte(uri))
		out[string(h[:])] = false
		return nil
	}); err != nil {
		return nil, err
	}
	if len(seen) != len(missing) {
		return nil, errors.New("incomplete hot record capture")
	}
	return out, nil
}

func validLabel(value, prefix string) bool {
	if value == "" {
		return true
	}
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+64 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, prefix))
	return err == nil
}

func reportBlockedKeys(p *protection.Policy) (map[string]bool, error) {
	out := map[string]bool{}
	for _, entry := range p.RecoveryPolicy().Entries {
		if !entry.Domain {
			normalized, _, err := report.Normalize(entry.Value)
			if err != nil {
				return nil, err
			}
			key := sha256.Sum256([]byte(normalized))
			out[string(key[:])] = true
		}
	}
	return out, nil
}

// A cohort needs metadata, not credential-bearing location strings. URL hashes
// remain opaque receipts; textual records with credential query names are omitted.
func sensitiveURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return true
	}
	for key := range u.Query() {
		key = strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
		switch key {
		case "password", "pass", "pwd", "token", "accesstoken", "refreshtoken", "idtoken", "apikey", "key", "secret", "authorization", "auth", "bearer", "session", "sessionid", "phpsessid", "signature", "sig", "xamzcredential", "xamzsignature", "xgoogsignature":
			return true
		}
	}
	return false
}
