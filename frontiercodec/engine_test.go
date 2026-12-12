package frontiercodec

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"
)

func TestEnginesDurableReopenAndDeletedCursor(t *testing.T) {
	for _, name := range []string{"badger", "pebble", "sqlite"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			open := func() Engine {
				var e Engine
				var err error
				switch name {
				case "badger":
					e, err = OpenBadger(root, 16<<20)
				case "pebble":
					e, err = OpenPebble(root, 16<<20)
				case "sqlite":
					e, err = OpenSQLite(root, 16<<20)
				}
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := open()
			ctx := context.Background()
			if err := e.Commit(ctx, []Mutation{{Record: Record{[]byte("p/a"), []byte("one")}}, {Record: Record{[]byte("p/b"), []byte("two")}}, {Record: Record{[]byte("p/c"), []byte("three")}}}); err != nil {
				t.Fatal(err)
			}
			if err := e.Commit(ctx, []Mutation{{Record: Record{Key: []byte("p/b")}, Delete: true}}); err != nil {
				t.Fatal(err)
			}
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			e = open()
			defer e.Close()
			rows, err := e.Scan(ctx, []byte("p/"), []byte("p/b"), 128)
			if err != nil || len(rows) != 1 || string(rows[0].Key) != "p/c" {
				t.Fatal(rows, err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := e.Commit(cancelled, []Mutation{{Record: Record{[]byte("p/d"), []byte("uncommitted")}}}); err == nil {
				t.Fatal("cancelled write acknowledged")
			}
			if _, err := e.Get(ctx, []byte("p/d")); err != ErrNotFound {
				t.Fatal("cancelled write persisted", err)
			}
		})
	}
}

func TestShardRoutingBudgetAndOwnership(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		m, err := NewManifest("sqlite", fmt.Sprintf("%x", sha256.Sum256(nil)), count, 64<<20)
		if err != nil {
			t.Fatal(err)
		}
		a, err := m.RouteSite("https://a.example.com/a")
		if err != nil {
			t.Fatal(err)
		}
		b, err := m.RouteSite("http://b.example.com/b")
		if err != nil || a != b {
			t.Fatal("site budget split across shards", a, b, err)
		}
		root := filepath.Join(t.TempDir(), "lab")
		lab, err := Create(root, m)
		if err != nil {
			t.Fatal(err)
		}
		if err := lab.Commit(context.Background(), a, []Mutation{{Record: Record{[]byte("key"), []byte("value")}}}); err != nil {
			t.Fatal(err)
		}
		stale := a
		stale.Epoch++
		if err := lab.Commit(context.Background(), stale, nil); err != ErrStaleOwner {
			t.Fatal(err)
		}
		if err := lab.Close(); err != nil {
			t.Fatal(err)
		}
		if err := lab.Commit(context.Background(), a, nil); err != ErrStaleOwner {
			t.Fatal("closed owner accepted write", err)
		}
	}
}

func TestSQLiteDurabilityAndDeletionPragmas(t *testing.T) {
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var synchronous, secure int
	var journal string
	if err = s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow("PRAGMA secure_delete").Scan(&secure); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if synchronous != 2 || secure != 1 || journal != "wal" {
		t.Fatalf("required durable/deletion settings: FULL=%d secure=%d journal=%s", synchronous, secure, journal)
	}
}
