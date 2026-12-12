package report

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func graphTables(t *testing.T, s *Store) map[string][32]byte {
	t.Helper()
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	result := make(map[string][32]byte)
	for _, name := range tables {
		// FTS may pack the same posting lists into different physical segments
		// when unrelated writes no longer separate record inserts. Verify its
		// content, doc sizes, statistics, MATCH results and integrity instead.
		if name == "records_text_segdir" || name == "records_text_segments" {
			continue
		}
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		r, err := s.db.Query(`SELECT * FROM ` + quoted + ` LIMIT 0`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := r.Columns()
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		order := make([]string, len(columns))
		for i := range order {
			order[i] = fmt.Sprint(i + 1)
		}
		r, err = s.db.Query(`SELECT * FROM ` + quoted + ` ORDER BY ` + strings.Join(order, ","))
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		for r.Next() {
			values := make([]interface{}, len(columns))
			pointers := make([]interface{}, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := r.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			h.Write(encoded)
			h.Write([]byte{'\n'})
		}
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		r.Close()
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		result[name] = sum
	}
	return result
}

func TestSourceGraphWriteOrderMatchesPreviousReceiver(t *testing.T) {
	ctx := context.Background()
	var stores [2]*Store
	for i := range stores {
		s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stores[i] = s
		if err := s.Discover(ctx, []URL{{URI: "http://target0.test/path/0", Origin: "http://source0.test/"}}); err != nil {
			t.Fatal(err)
		}
	}
	applyReference := func(batch SourceReportBatch) error {
		return stores[0].batch(ctx, func(tx *sql.Tx) error {
			cache := newWriteCache()
			defer cache.close()
			_, err := stores[0].applyReferenceReportSourceTx(ctx, tx, cache, batch)
			return err
		})
	}
	for round := 0; round < 20; round++ {
		batch := SourceReportBatch{Source: "ordered/owner", After: int64(round * 3), Through: int64(round*3 + 3)}
		for event := 0; event < 3; event++ {
			u := SourceReport{Sequence: batch.After + int64(event+1)}
			for j := 0; j < 40; j++ {
				u.Edges = append(u.Edges, URL{URI: fmt.Sprintf("http://target%d.test/path/%d#fragment", (round+j)%23, (j+event)%17), Origin: fmt.Sprintf("http://source%d.test/", (j+round)%7)})
			}
			u.Edges = append(u.Edges, u.Edges[0], URL{URI: u.Edges[0].URI, Origin: "http://independent.test/"}, URL{URI: "http://self.test/", Origin: "http://self.test/"})
			for j := 0; j < 6; j++ {
				u.Visited = append(u.Visited, u.Edges[j].URI)
			}
			u.Visited = append(u.Visited, fmt.Sprintf("http://visited%d.test/", round), "http://bücher.test:80/a#fragment")
			u.Record = &SavedRecord{Key: fmt.Sprintf("attempt-%d", u.Sequence), URI: "http://record.test/a", Host: "record.test", Timestamp: u.Sequence, Status: 200, Outcome: "success", Title: fmt.Sprintf("Synthetic title term%d", u.Sequence)}
			batch.Updates = append(batch.Updates, u)
		}
		for replay := 0; replay < 2; replay++ {
			if err := applyReference(batch); err != nil {
				t.Fatal(err)
			}
			if _, err := stores[1].ApplyReportSource(ctx, batch.Source, batch.After, batch.Through, batch.Updates); err != nil {
				t.Fatal(err)
			}
			for _, s := range stores {
				if _, err := s.db.Exec(`INSERT INTO records_text(records_text) VALUES('integrity-check')`); err != nil {
					t.Fatal("FTS integrity", err)
				}
				for _, query := range []string{"synthetic", `"synthetic title"`, "absenttoken"} {
					rows, err := s.db.Query(`SELECT s.key FROM saved_records s JOIN records_text ON records_text.docid=s.id WHERE records_text MATCH ? ORDER BY s.key`, query)
					if err != nil {
						t.Fatal(err)
					}
					count := 0
					for rows.Next() {
						var key string
						if err := rows.Scan(&key); err != nil {
							t.Fatal(err)
						}
						count++
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					rows.Close()
					want := (round + 1) * 3
					if query == "absenttoken" {
						want = 0
					}
					if count != want {
						t.Fatalf("FTS query %q: %d records, want %d", query, count, want)
					}
				}
				// Posting lists must still map an individual term to its original
				// record ID, rather than merely returning the right total count.
				for id := batch.After + 1; id <= batch.Through; id++ {
					var key string
					err := s.db.QueryRow(`SELECT s.key FROM saved_records s JOIN records_text ON records_text.docid=s.id WHERE records_text MATCH ?`, fmt.Sprintf("term%d", id)).Scan(&key)
					if err != nil || key != fmt.Sprintf("attempt-%d", id) {
						t.Fatal("FTS record identity changed", id, key, err)
					}
				}
			}
			want, got := graphTables(t, stores[0]), graphTables(t, stores[1])
			if len(want) != len(got) {
				t.Fatal("table inventory changed")
			}
			for table, hash := range want {
				if got[table] != hash {
					t.Fatalf("round %d replay %d: %s differs", round, replay, table)
				}
			}
		}
	}
}
