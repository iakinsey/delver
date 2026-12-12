package frontiercodec

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestPebbleCompactionRetainsCommittedValuesAndDeletions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pebble")
	p, err := OpenPebble(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	for generation := 0; generation < 3; generation++ {
		for offset := 0; offset < 2048; offset += 128 {
			var changes []Mutation
			for i := offset; i < offset+128; i++ {
				changes = append(changes, Mutation{Record: Record{Key: []byte(fmt.Sprintf("key/%08d", i)), Value: []byte(fmt.Sprintf("value/%d/%d", generation, i))}, Delete: generation == 2 && i%7 == 0})
			}
			if err = p.Commit(ctx, changes); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = p.CompactStoredRange(ctx); err != nil {
		t.Fatal(err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	p, err = OpenPebble(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for i := 0; i < 2048; i++ {
		value, err := p.Get(ctx, []byte(fmt.Sprintf("key/%08d", i)))
		if i%7 == 0 {
			if err != ErrNotFound {
				t.Fatalf("deleted key %d: %v", i, err)
			}
		} else if err != nil || !bytes.Equal(value, []byte(fmt.Sprintf("value/2/%d", i))) {
			t.Fatalf("changed key %d: %q, %v", i, value, err)
		}
	}
	for i := 2048; i < 4096; i++ {
		if _, err := p.Get(ctx, []byte(fmt.Sprintf("key/%08d", i))); err != ErrNotFound {
			t.Fatalf("negative lookup %d: %v", i, err)
		}
	}
}
