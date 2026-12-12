package frontier

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
)

func capturedCoreInputs(b *testing.B) (string, string) {
	b.Helper()
	root, input := os.Getenv("DELVER_FRONTIERLAB_CURRENT_ROOT"), os.Getenv("DELVER_FRONTIERLAB_INPUT")
	if root == "" || input == "" {
		b.Fatal("DELVER_FRONTIERLAB_CURRENT_ROOT and DELVER_FRONTIERLAB_INPUT are required")
	}
	return root, input
}

// Fixture creation is selected explicitly with -benchtime=1x. Its counts are
// not a publication/HTML throughput measurement. Inputs are the same protected
// primary-record cohort used by the three engine prototypes.
func BenchmarkPrepareCapturedCurrentFrontier(b *testing.B) {
	if b.N != 1 {
		b.Fatal("fixture preparation requires -benchtime=1x")
	}
	root, input := capturedCoreInputs(b)
	if err := os.Mkdir(root, 0700); err != nil {
		b.Fatal(err)
	}
	db, err := badger.Open(frontierOptions(filepath.Join(root, "db"), 64))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	model := originCatalogModel{db: db, legacyCeiling: 1<<62 - 1}
	f, err := os.Open(input)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	rows := make([]ReplayPrimaryRecord, 0, 128)
	count := 0
	last := time.Now()
	flush := func() error {
		return db.Update(func(tx *badger.Txn) error {
			candidates := make([]Candidate, 0, len(rows))
			for _, row := range rows {
				if _, e := model.intern(tx, row.Candidate.Request.URI, row.ID); e != nil {
					return e
				}
				candidates = append(candidates, row.Candidate)
			}
			return model.putBatch(tx, candidates, time.Now().UnixNano())
		})
	}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		var row ReplayPrimaryRecord
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		if row.ID == 0 {
			b.Fatal("source ID missing")
		}
		rows = append(rows, row)
		count++
		if len(rows) == 128 {
			if err = flush(); err != nil {
				b.Fatal(err)
			}
			rows = rows[:0]
		}
		if time.Since(last) > 2*time.Second {
			b.Logf("prepared %d source records", count)
			last = time.Now()
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if len(rows) > 0 {
		if err = flush(); err != nil {
			b.Fatal(err)
		}
	}
	if err = db.Sync(); err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(count), "source_records")
}

func BenchmarkCapturedCurrentFrontierCycle(b *testing.B) {
	root, input := capturedCoreInputs(b)
	if _, err := os.Stat(filepath.Join(root, "db", "MANIFEST")); err != nil {
		b.Fatal(err)
	}
	db, err := badger.Open(frontierOptions(filepath.Join(root, "db"), 64))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	model := originCatalogModel{db: db, legacyCeiling: 1<<62 - 1}
	f, err := os.Open(input)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var rows []Candidate
	origins := map[string]bool{}
	spread := os.Getenv("DELVER_FRONTIERLAB_COHORT") == "origins"
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		var row ReplayPrimaryRecord
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		if catalogPending(row.Candidate) && !row.TrapExcluded {
			if spread && origins[row.HTTPOrigin] {
				continue
			}
			origins[row.HTTPOrigin] = true
			rows = append(rows, row.Candidate)
			if len(rows) == 128 {
				break
			}
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if len(rows) == 0 || !spread && len(rows) != 128 {
		b.Fatal("captured pending cohort is incomplete")
	}
	var owner sync.Mutex
	var variants [2][]Candidate
	for variant, reason := range []string{"connection", "timeout"} {
		variants[variant] = append([]Candidate(nil), rows...)
		for i := range variants[variant] {
			variants[variant][i].LastFailure = reason
		}
	}
	var step uint64
	b.SetParallelism(8)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			owner.Lock()
			rows := variants[step%2]
			step++
			_, _, err := model.candidates(context.Background(), "breadth_first", catalogClass(rows[0]), time.Now().UnixNano(), 1, 4096, func(string) bool { return true })
			if err == nil {
				err = db.Update(func(tx *badger.Txn) error { return model.putBatch(tx, rows, time.Now().UnixNano()) })
			}
			owner.Unlock()
			if err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(len(rows)), "records/cycle")
}
