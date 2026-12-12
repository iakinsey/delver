package frontiercodec

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
)

func TestBadgerReadPublicationAndRetiredLeases(t *testing.T) {
	s, err := OpenBadger(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("k"), []byte("old")}}}); err != nil {
		t.Fatal(err)
	}
	old, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Model the interval between durability and read-publication. A reader must
	// use the last published commit rather than enter Badger's current watermark.
	if err = s.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("k"), []byte("new")) }); err != nil {
		t.Fatal(err)
	}
	before, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if value, err := before.Get(ctx, []byte("k")); err != nil || string(value) != "old" {
		t.Fatal("unpublished commit leaked into selection", string(value), err)
	}
	before.Close()
	before.Close() // a lease releases ownership exactly once.
	s.publishReadView()
	current, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if value, err := current.Get(ctx, []byte("k")); err != nil || string(value) != "new" {
		t.Fatal("commit not visible after publication", string(value), err)
	}
	if value, err := old.Get(ctx, []byte("k")); err != nil || string(value) != "old" {
		t.Fatal("retired snapshot discarded while leased", string(value), err)
	}
	current.Close()
	old.Close()
	old.Close()
}
