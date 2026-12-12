package report

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNativeProjectionTransactionCachePreservesEdgesAndURLs(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	batches := []SourceReportBatch{}
	for owner := 0; owner < 2; owner++ {
		edges := []URL{}
		for i := 0; i < 128; i++ {
			edges = append(edges, URL{URI: fmt.Sprintf("https://target%d.test/%d", i%8, i), Origin: fmt.Sprintf("https://source%d.test/", owner)})
		}
		batches = append(batches, SourceReportBatch{Source: fmt.Sprintf("owner/%d", owner), Through: 1, Updates: []SourceReport{{Sequence: 1, Edges: edges}}})
	}
	if _, err = s.ApplyReportSources(ctx, batches); err != nil {
		t.Fatal(err)
	}
	c, err := s.Counts(ctx)
	if err != nil || c.Known != 128 || c.Edges != 16 {
		t.Fatal(c, err)
	}
	// A new transaction must not reuse an edge observation after its deletion.
	if _, err = s.db.ExecContext(ctx, "DELETE FROM edges"); err != nil {
		t.Fatal(err)
	}
	for i := range batches {
		batches[i].After = 1
		batches[i].Through = 2
		batches[i].Updates[0].Sequence = 2
	}
	if _, err = s.ApplyReportSources(ctx, batches); err != nil {
		t.Fatal(err)
	}
	var edges int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM edges").Scan(&edges); err != nil || edges != 16 {
		t.Fatal(edges, err)
	}
}

func BenchmarkNativeReportRepeatedOrigins(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "report.sqlite"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	edges := make([]URL, 128)
	for i := range edges {
		edges[i] = URL{URI: fmt.Sprintf("https://target%d.test/%d", i%8, i), Origin: "https://source.test/"}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq := int64(i + 1)
		if _, err = s.ApplyReportSource(ctx, "bench/source", seq-1, seq, []SourceReport{{Sequence: seq, Edges: edges}}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestNativeProjectionMatchesOrdinaryDiscoveryForURLAliases(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	native, err := Open(filepath.Join(root, "native.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	ordinary, err := Open(filepath.Join(root, "ordinary.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ordinary.Close()
	targets := []string{"HTTPS://EXAMPLE.test:443/a#fragment", "https://example.test/a", "https://é.test/a%20b", "http://[::1]:80/a", "http://example.test:8080/a?x=1", "https://other.test/"}
	origins := []string{"HTTPS://SOURCE.test:443/path#fragment", "https://source.test/other", "http://source.test:81/", "https://é.test/from"}
	batches := []SourceReportBatch{}
	for owner, origin := range origins {
		edges := []URL{}
		for i := 0; i < 128; i++ {
			edges = append(edges, URL{URI: targets[i%len(targets)], Origin: origin})
		}
		if err = ordinary.Discover(ctx, edges); err != nil {
			t.Fatal(err)
		}
		batches = append(batches, SourceReportBatch{Source: fmt.Sprintf("source/%d", owner), Through: 1, Updates: []SourceReport{{Sequence: 1, Edges: edges}}})
	}
	if _, err = native.ApplyReportSources(ctx, batches); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"SELECT name FROM hosts ORDER BY name",
		"SELECT hex(key)||'/'||h.name||'/'||responded FROM urls JOIN hosts h ON h.id=urls.host ORDER BY 1",
		"SELECT a.name||' -> '||b.name FROM edges JOIN hosts a ON a.id=edges.source JOIN hosts b ON b.id=edges.target ORDER BY 1",
	} {
		read := func(s *Store) []string {
			rows, err := s.db.QueryContext(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := []string{}
			for rows.Next() {
				var value string
				if err = rows.Scan(&value); err != nil {
					t.Fatal(err)
				}
				out = append(out, value)
			}
			if err = rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		}
		got, want := read(native), read(ordinary)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v; want %v", query, got, want)
		}
	}
}

func BenchmarkNativeReportDuplicateURLs(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "report.sqlite"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	edges := make([]URL, 128)
	for i := range edges {
		edges[i] = URL{URI: fmt.Sprintf("https://target.test/%d", i%8), Origin: "https://source.test/"}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq := int64(i + 1)
		if _, err = s.ApplyReportSource(ctx, "bench/duplicates", seq-1, seq, []SourceReport{{Sequence: seq, Edges: edges, Visited: []string{"https://target.test/0"}}}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestProjectionURLReusePreservesVisitedAndTransactionBoundaries(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	uri := "https://target.test/page"
	apply := func(seq int64) {
		t.Helper()
		_, err := s.ApplyReportSource(ctx, "cache/visited", seq-1, seq, []SourceReport{{Sequence: seq, Edges: []URL{{URI: uri}, {URI: uri}}, Visited: []string{uri, uri}}})
		if err != nil {
			t.Fatal(err)
		}
		var count, responded int
		if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*),COALESCE(SUM(responded),0) FROM urls").Scan(&count, &responded); err != nil || count != 1 || responded != 1 {
			t.Fatal(count, responded, err)
		}
	}
	apply(1)
	// A later transaction must restore a removed row, including its visited state.
	if _, err = s.db.ExecContext(ctx, "DELETE FROM urls"); err != nil {
		t.Fatal(err)
	}
	apply(2)
}
