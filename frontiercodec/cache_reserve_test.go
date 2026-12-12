package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheReserveSharesBudgetAndSurvivesMovement(t *testing.T) {
	m, err := NewManifest("badger", strings.Repeat("a", 64), 4, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, reserve := range []int64{-1, 17 << 20} {
		if rejected, err := OpenWithCacheReserve(root, reserve); err == nil {
			rejected.Close()
			t.Fatalf("accepted invalid reserve %d", reserve)
		}
	}
	l, err = OpenWithCacheReserve(root, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	check := func() {
		t.Helper()
		for _, shard := range l.shards {
			opts := shard.engine.(*Badger).db.Opts()
			if opts.BlockCacheSize != (30<<20)/4/4 {
				t.Fatalf("unshared cache: %d", opts.BlockCacheSize)
			}
		}
		if l.manifest.BudgetBytes != 32<<20 {
			t.Fatal("persisted budget changed")
		}
	}
	check()
	if _, _, err = l.MoveShard(context.Background(), m.Owners[0]); err != nil {
		t.Fatal(err)
	}
	check()
}
