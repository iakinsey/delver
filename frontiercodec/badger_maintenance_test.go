package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestBadgerOfflineCompactionPreservesExactLogicalState(t *testing.T) {
	s, err := OpenBadger(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for pass := 0; pass < 3; pass++ {
		for start := 0; start < 1000; start += 32 {
			var rows []Mutation
			for i := start; i < min(start+32, 1000); i++ {
				rows = append(rows, Mutation{Record: Record{[]byte(fmt.Sprintf("key/%08d", i)), []byte(fmt.Sprint(pass, i))}, Delete: pass == 2 && i%3 == 0})
			}
			if err = s.Commit(ctx, rows); err != nil {
				t.Fatal(err)
			}
		}
	}
	before, err := s.StorageFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reference, err := Walk(ctx, scanOnlyEngine{s}, nil)
	if err != nil || before != reference {
		t.Fatal("streaming fingerprint differs", before, reference, err)
	}
	if err = s.CompactStoredRange(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.StorageFingerprint(ctx)
	if err != nil || before != after {
		t.Fatal("compaction changed state", before, after, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = s.CompactStoredRange(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
