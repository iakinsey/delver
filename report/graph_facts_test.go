package report

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGraphFactsUseExactHostsAndDirectedEdgesWithoutMutation(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Discover(ctx, []URL{{URI: "https://target.test/a", Origin: "http://source.test/root"}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		edge  URL
		known bool
	}{
		{"edge", URL{"https://target.test/a", "http://source.test/root"}, true},
		{"graph is not URL proof", URL{"https://target.test/unseen", "http://source.test/elsewhere"}, true},
		{"reverse", URL{"http://source.test/", "https://target.test/"}, false},
		{"unknown source", URL{"https://target.test/a", "http://unknown.test/"}, false},
		{"unknown target", URL{"https://unknown.test/a", "http://source.test/"}, false},
		{"subdomain", URL{"https://sub.target.test/a", "http://source.test/"}, false},
		{"self", URL{"https://target.test/a", "http://target.test/"}, true},
		{"no origin", URL{"https://target.test/a", ""}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			present, err := s.HasGraphFacts(ctx, []URL{test.edge, test.edge})
			if err != nil || present != test.known {
				t.Fatal(present, err)
			}
		})
	}
	after, err := s.Counts(ctx)
	if err != nil || after != before {
		t.Fatal("read-only proof changed report state", before, after, err)
	}
	query, args, err := graphFactsQuery([]URL{{URI: "https://target.test/a", Origin: "http://source.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	indexed := 0
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "SEARCH t ") || strings.Contains(detail, "SEARCH s ") || strings.Contains(detail, "SEARCH e ") {
			indexed++
		}
	}
	if err := rows.Err(); err != nil || indexed != 3 {
		t.Fatal("host/edge proof did not use bounded index lookups", indexed, err)
	}
}

func TestGraphFactsRejectInvalidAndCancelledProbes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.HasGraphFacts(ctx, nil); err != context.Canceled {
		t.Fatal(err)
	}
	for _, edges := range [][]URL{{{URI: "://invalid"}}, make([]URL, 129)} {
		if _, err := s.HasGraphFacts(context.Background(), edges); err == nil {
			t.Fatal("invalid probe accepted")
		}
	}
}

func TestGraphFactsBusyLedgerDoesNotInheritWriterTimeout(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	edges := []URL{{URI: "http://target.test/", Origin: "http://source.test/"}}
	if err := s.Discover(context.Background(), edges); err != nil {
		t.Fatal(err)
	}
	s.db.SetMaxIdleConns(0)
	peer, err := sql.Open("sqlite3", "file:"+s.path+"?_locking_mode=EXCLUSIVE&_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := peer.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	if present, err := s.HasGraphFacts(ctx, edges); err == nil || present {
		t.Fatal("busy proof did not fail open", present, err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatal("optional proof waited for ordinary SQLite busy timeout", elapsed)
	}
	if _, err := peer.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	// SQLite's EXCLUSIVE locking mode retains its lock until connection close.
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	if present, err := s.HasGraphFacts(context.Background(), edges); err != nil || !present {
		t.Fatal("probe did not recover", present, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HasGraphFacts(context.Background(), edges); err != sql.ErrConnDone {
		t.Fatal("closed ledger accepted proof", err)
	}
}
