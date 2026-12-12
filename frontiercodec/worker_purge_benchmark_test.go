package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iakinsey/delver/protection"
)

type purgeCohortEngine struct {
	Engine
	upper         uint64
	gets, scanned *atomic.Int64
}
type purgeCohortView struct {
	ReadView
	upper         uint64
	gets, scanned *atomic.Int64
}

func (e purgeCohortEngine) Commit(context.Context, []Mutation) error {
	return errors.New("read-only cleanup benchmark attempted a mutation")
}
func (e purgeCohortEngine) ReadView(ctx context.Context) (ReadView, error) {
	v, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return purgeCohortView{v, e.upper, e.gets, e.scanned}, nil
}
func (e purgeCohortEngine) Get(ctx context.Context, key []byte) ([]byte, error) {
	e.gets.Add(1)
	return e.Engine.Get(ctx, key)
}
func (v purgeCohortView) Get(ctx context.Context, key []byte) ([]byte, error) {
	v.gets.Add(1)
	return v.ReadView.Get(ctx, key)
}
func (v purgeCohortView) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	if string(prefix) != "url/" && string(prefix) != "state/" {
		return nil, nil
	}
	last := identity(string(prefix), int64(v.upper))
	if bytes.Compare(after, last) >= 0 {
		return nil, nil
	}
	rows, err := v.ReadView.Scan(ctx, prefix, after, limit)
	if err != nil {
		return nil, err
	}
	n := 0
	for n < len(rows) && bytes.Compare(rows[n].Key, last) <= 0 {
		n++
	}
	rows = rows[:n]
	v.scanned.Add(int64(len(rows)))
	return rows, nil
}

// This opt-in read-phase screen uses the actual captured, larger-than-cache
// database. A bounded ID prefix on each owner limits execution time; no database
// is rebuilt and writes are forbidden. It is not a full purge or RPS benchmark.
// Example: DELVER_FRONTIERLAB_ROOT=... DELVER_FRONTIERLAB_POLICY_DB=... go test
// -run '^$' -bench '^BenchmarkCapturedURLCleanupReadCohort$' -benchtime=1x .
func BenchmarkCapturedURLCleanupReadCohort(b *testing.B) {
	b.StopTimer()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(os.Getenv("DELVER_FRONTIERLAB_ROOT"))
	if err != nil {
		b.Fatal("closed captured frontier required", err)
	}
	if !strings.HasPrefix(root, "/var/lib/delver-experiments/") {
		b.Fatal("isolated capture path required")
	}
	policyPath, err := filepath.EvalSymlinks(os.Getenv("DELVER_FRONTIERLAB_POLICY_DB"))
	if err != nil || !strings.HasPrefix(policyPath, "/var/lib/delver-experiments/") {
		b.Fatal("isolated current protection database required", err)
	}
	l, err := openLab(root, true)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	var gets, scanned atomic.Int64
	cohort := 0
	for _, shard := range l.shards {
		var after []byte
		var maximum uint64
		count := 0
		for count < 1024 {
			rows, err := shard.engine.Scan(ctx, []byte("url/"), after, min(128, 1024-count))
			if err != nil {
				b.Fatal(err)
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				id, err := decodeIdentityKey(row.Key, "url/")
				if err != nil {
					b.Fatal(err)
				}
				maximum = uint64(id)
				count++
			}
			after = rows[len(rows)-1].Key
		}
		if count == 0 {
			b.Fatal("empty captured owner")
		}
		cohort += count
		shard.engine = purgeCohortEngine{shard.engine, maximum, &gets, &scanned}
	}
	// The method's read-only participant needs its storage and protection owner,
	// not worker activation, queues, counters or a second legacy detector store.
	s := &WorkerStore{lab: l, policy: policy}
	gets.Store(0)
	scanned.Store(0)
	b.ReportAllocs()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		if err = s.PurgeURLState(ctx, func(string) bool { return false }); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(cohort), "URLs/op")
	b.ReportMetric(float64(gets.Load())/float64(b.N), "point-reads/op")
	b.ReportMetric(float64(scanned.Load())/float64(b.N), "scanned-rows/op")
}
