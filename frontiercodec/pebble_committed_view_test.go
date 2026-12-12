package frontiercodec

import (
	"context"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"testing"
)

func TestPebbleReadViewsRequireConfirmedPublication(t *testing.T) {
	s, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("key"), []byte("old")}}}); err != nil {
		t.Fatal(err)
	}
	old, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	// Model an applied WAL batch before its durability confirmation. A raw engine
	// snapshot sees it; our published view must not acknowledge it as durable.
	if err = s.db.Set([]byte("key"), []byte("new"), pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	view, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := view.Get(ctx, []byte("key"))
	if err != nil || string(raw) != "old" {
		t.Fatal("unconfirmed write became visible", string(raw), err)
	}
	view.Close()
	view.Close()
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("key"), []byte("new")}}}); err != nil {
		t.Fatal(err)
	}
	latest, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer latest.Close()
	raw, err = latest.Get(ctx, []byte("key"))
	if err != nil || string(raw) != "new" {
		t.Fatal("confirmed write unavailable", string(raw), err)
	}
	raw, err = old.Get(ctx, []byte("key"))
	if err != nil || string(raw) != "old" {
		t.Fatal("retired lease lost its version", string(raw), err)
	}
}
