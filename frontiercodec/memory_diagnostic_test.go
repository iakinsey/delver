package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
)

func TestMemoryDiagnosticSnapshotMergeBudgetAndUnchangedBase(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 1, 16<<20)
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	owner := m.Owners[0]
	gold := map[string]string{}
	for batch := 0; batch < 8; batch++ {
		var rows []Mutation
		for j := 0; j < 128; j++ {
			key := fmt.Sprintf("p/%04d", batch*128+j)
			gold[key] = key
			rows = append(rows, Mutation{Record: Record{[]byte(key), []byte(key)}})
		}
		if err = l.Commit(ctx, owner, rows); err != nil {
			t.Fatal(err)
		}
	}
	before, err := Walk(ctx, l.shards[0].engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.EnableMemoryOnlyDiagnostic(ctx, 1<<20); err != nil {
		t.Fatal(err)
	}
	engine := l.shards[0].engine
	old, err := engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1024; i++ {
		key := fmt.Sprintf("p/%04d", i)
		row := Mutation{Record: Record{[]byte(key), []byte("changed")}}
		if i%3 == 0 {
			row.Delete = true
			delete(gold, key)
		} else {
			gold[key] = "changed"
		}
		if err = l.Commit(ctx, owner, []Mutation{row}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("p/%04d/a", i)
		gold[key] = "new"
		if err = l.Commit(ctx, owner, []Mutation{{Record: Record{[]byte(key), []byte("new")}}}); err != nil {
			t.Fatal(err)
		}
	}
	if value, err := old.Get(ctx, []byte("p/0000")); err != nil || string(value) != "p/0000" {
		t.Fatal("old snapshot changed", string(value), err)
	}
	old.Close()
	want := make([]Record, 0, len(gold))
	for key, value := range gold {
		want = append(want, Record{[]byte(key), []byte(value)})
	}
	sort.Slice(want, func(i, j int) bool { return string(want[i].Key) < string(want[j].Key) })
	for _, limit := range []int{1, 7, 128} {
		var got []Record
		var after []byte
		for {
			rows, err := engine.Scan(ctx, []byte("p/"), after, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) == 0 {
				break
			}
			got = append(got, rows...)
			after = rows[len(rows)-1].Key
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("merged pagination changed order/values at limit%d", limit)
		}
	}
	rows, err := engine.Scan(ctx, []byte("p/000"), []byte("p/0000"), 128)
	if err != nil || len(rows) == 0 || string(rows[0].Key) != "p/0000/a" {
		t.Fatal("deleted cursor/prefix boundary", rows, err)
	}
	if err = l.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("too-large"), make([]byte, 2<<20)}}}); !errors.Is(err, errDiagnosticMemoryBudget) {
		t.Fatal("budget accepted", err)
	}
	if _, err = engine.Get(ctx, []byte("too-large")); err != ErrNotFound {
		t.Fatal("failed batch changed state", err)
	}
	if _, _, err = l.MoveShard(ctx, owner); err == nil {
		t.Fatal("non-durable movement accepted")
	}
	if _, err = l.CloneEngine(ctx, filepath.Join(t.TempDir(), "clone"), "badger"); err == nil {
		t.Fatal("non-durable clone accepted")
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if unsafe, openErr := Open(root); openErr == nil {
		unsafe.Close()
		t.Fatal("used non-durable workspace reopened without fixture restoration")
	}
	// Restore the original manifest solely to prove its captured KV contents
	// were never changed by the diagnostic overlay.
	if err = WriteManifest(root, m); err != nil {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	after, err := Walk(ctx, l.shards[0].engine, nil)
	if err != nil || before != after {
		t.Fatal("diagnostic modified captured database", before, after, err)
	}
}

func TestMemoryDiagnosticKeepsPolicyWriteFenceAndRejectsCleanupCertification(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("b", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableMemoryOnlyDiagnostic(ctx, 8<<20); err != nil {
		t.Fatal(err)
	}
	policy := checkedPolicy(t)
	cfg := policy.Configuration()
	if err = policy.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	op := checkedOperation{ID: "blocked-delivery", Coordinator: m.Owners[0], Refs: []string{"https://blocked.test/"}, Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("result"), []byte("must-not-write")}}}}}}
	if err = l.commitCheckedOperation(ctx, op, policy); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("policy bypass", err)
	}
	if _, err = l.shards[1].engine.Get(ctx, []byte("result")); err != ErrNotFound {
		t.Fatal("blocked write published", err)
	}
	store := &WorkerStore{lab: l}
	if err = store.PurgeMatching(ctx, func(string) bool { return true }); !errors.Is(err, errDiagnosticPhysicalCleanup) {
		t.Fatal("diagnostic claimed physical cleanup", err)
	}
	if err = store.VerifyNoMatches(ctx, func(string) bool { return true }); !errors.Is(err, errDiagnosticPhysicalCleanup) {
		t.Fatal("diagnostic certified physical cleanup", err)
	}
}

func TestMemoryDiagnosticOpensCapturedEngineReadOnly(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest(kind, strings.Repeat("c", 64), 1, 16<<20)
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("base"), []byte("old")}}}); err != nil {
				t.Fatal(err)
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = OpenMemoryOnlyDiagnostic(ctx, root, 4<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			overlay := l.shards[0].engine.(*diagnosticMemoryEngine)
			if err = overlay.base.Commit(ctx, []Mutation{{Record: Record{[]byte("base"), []byte("unsafe")}}}); err == nil {
				t.Fatal("captured database accepted a write")
			}
			if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("base"), []byte("new")}}}); err != nil {
				t.Fatal(err)
			}
			value, err := overlay.pinned.Get(ctx, []byte("base"))
			if err != nil || string(value) != "old" {
				t.Fatal("captured base changed", string(value), err)
			}
			value, err = overlay.Get(ctx, []byte("base"))
			if err != nil || string(value) != "new" {
				t.Fatal("overlay lost mutation", string(value), err)
			}
		})
	}
}
