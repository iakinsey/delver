//go:build delver_diagnostics && sqlite_trace

package report

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/mattn/go-sqlite3"
)

// Explicit, read-only diagnosis against operator-selected report metadata:
// go test -tags delver_diagnostics,sqlite_trace ./report -run TestReadOnlyHostReportProfile -v
// DELVER_HOST_REPORT_DIAGNOSTIC_INPUT must name private JSON containing
// report_path, optional host, and a current protection recovery_policy snapshot.
// No worker, sink, HTTP destination, schema initialization, or expanded SQL runs.
func TestReadOnlyHostReportProfile(t *testing.T) {
	var input struct {
		Path   string                    `json:"report_path"`
		Host   string                    `json:"host"`
		Policy protection.RecoveryPolicy `json:"policy"`
	}
	path := os.Getenv("DELVER_HOST_REPORT_DIAGNOSTIC_INPUT")
	if path == "" {
		t.Fatal("DELVER_HOST_REPORT_DIAGNOSTIC_INPUT is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(input.Path) {
		t.Fatal("absolute report path required")
	}
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	entries := append([]protection.Entry(nil), input.Policy.Entries...)
	for _, target := range input.Policy.Targets {
		entries = append(entries, protection.Entry{Value: target.Site, Domain: true})
	}
	list := protection.List{ID: "diagnostic", Name: "Diagnostic snapshot", Enabled: true, Updated: time.Now(), Refresh: "6h", Entries: entries}
	if err = policy.Update(policy.Configuration().Revision, []protection.List{list}, policy.Configuration().Rules); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	statements := map[uintptr]string{}
	profiles := []map[string]interface{}{}
	sql.Register("delver-readonly-diagnostic", &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		return conn.SetTrace(&sqlite3.TraceConfig{EventMask: sqlite3.TraceStmt | sqlite3.TraceProfile, Callback: func(info sqlite3.TraceInfo) int {
			mu.Lock()
			defer mu.Unlock()
			if info.EventCode == sqlite3.TraceStmt {
				statements[info.StmtHandle] = info.StmtOrTrigger
			}
			if info.EventCode == sqlite3.TraceProfile {
				profiles = append(profiles, map[string]interface{}{"sql": statements[info.StmtHandle], "ns": info.RunTimeNanosec})
			}
			return 0
		}})
	}})
	db, err := sql.Open("delver-readonly-diagnostic", "file:"+input.Path+"?mode=ro&_query_only=on&_busy_timeout=1000&_cache_size=-2048")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	store := &Store{db: db, path: input.Path, policy: policy}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var recordsTime time.Duration
	if os.Getenv("DELVER_HOST_REPORT_DIAGNOSTIC_VISITED") == "1" {
		rows, e := db.QueryContext(ctx, "SELECT name FROM hosts ORDER BY visited DESC LIMIT 100")
		if e != nil {
			t.Fatal(e)
		}
		for rows.Next() {
			var name string
			if e = rows.Scan(&name); e != nil {
				t.Fatal(e)
			}
			if policy.CheckOrigin(site.HTTPURL(name)) == nil {
				input.Host = name
				break
			}
		}
		rows.Close()
		if input.Host == "" {
			t.Fatal("no eligible recorded host")
		}
	}
	if input.Host == "" {
		at := time.Now()
		rows, e := store.Records(ctx, RecordQuery{Limit: 50})
		recordsTime = time.Since(at)
		if e != nil {
			t.Fatal(e)
		}
		if len(rows) == 0 {
			t.Fatal("no eligible saved records")
		}
		input.Host = rows[0].Host
	}
	selected, _ := json.Marshal(map[string]string{"host": input.Host})
	if err := os.WriteFile(path+".selected-host.json", selected, 0600); err != nil {
		t.Fatal(err)
	}
	var hostRecords int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM saved_records WHERE host=?", input.Host).Scan(&hostRecords); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DELVER_HOST_REPORT_DIAGNOSTIC_ROW_ORDER") == "1" {
		reader, err := store.protectedReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		_, match, err := policy.DestinationPayloadFilter()
		if err != nil {
			t.Fatal(err)
		}
		var checks int64
		var checkTime time.Duration
		if err = reader.Raw(func(driver interface{}) error {
			return driver.(*sqlite3.SQLiteConn).RegisterFunc("report_visible_uri", func(raw string) bool {
				at := time.Now()
				normal, _, err := Normalize(raw)
				allowed := err == nil && !match(normal)
				checks++
				checkTime += time.Since(at)
				return allowed
			}, true)
		}); err != nil {
			t.Fatal(err)
		}
		query := `SELECT count(*),coalesce(sum(outcome='success'),0),coalesce(sum(outcome='failed'),0),min(nullif(ts,0)),max(nullif(ts,0)),avg(nullif(json_extract(payload,'$.duration_ms'),0)),coalesce(sum(json_extract(payload,'$.bytes_received')),0),coalesce(sum(json_extract(payload,'$.bytes_stored')),0) FROM saved_records WHERE id IN (SELECT id FROM saved_records WHERE host=?) AND report_visible_uri(uri)`
		at := time.Now()
		var attempts, successes, failures, received, stored int64
		var first, last sql.NullInt64
		var duration sql.NullFloat64
		err = reader.QueryRowContext(ctx, query, input.Host).Scan(&attempts, &successes, &failures, &first, &last, &duration, &received, &stored)
		encoded, _ := json.Marshal(map[string]interface{}{"policy_checks": checks, "policy_check_ns": checkTime.Nanoseconds(), "row_order": true, "duration_ns": time.Since(at).Nanoseconds(), "host_records": hostRecords, "attempts": attempts, "error": fmt.Sprint(err)})
		t.Log(string(encoded))
		if err != nil {
			t.Error(err)
		}
		return
	}
	started := time.Now()
	result, reportErr := store.HostReport(ctx, input.Host)
	plans := []string{}
	planRows, planErr := db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT count(*),sum(outcome='success'),avg(json_extract(payload,'$.duration_ms')) FROM saved_records WHERE host=? AND report_visible_uri(uri)", input.Host)
	if planErr == nil {
		for planRows.Next() {
			var a, b, c int
			var detail string
			if e := planRows.Scan(&a, &b, &c, &detail); e != nil {
				t.Fatal(e)
			}
			plans = append(plans, detail)
		}
		planRows.Close()
	}
	out := map[string]interface{}{"duration_ns": time.Since(started).Nanoseconds(), "host_records": hostRecords, "host_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(input.Host))), "records_ns": recordsTime.Nanoseconds(), "attempts": result.Attempts, "profiles": profiles, "query_only": true, "query_plan": plans, "policy_digest": input.Policy.Digest}
	if reportErr != nil {
		out["error"] = reportErr.Error()
	}
	encoded, _ := json.Marshal(out)
	t.Log(string(encoded))
	if reportErr != nil {
		t.Error(reportErr)
	}
}
