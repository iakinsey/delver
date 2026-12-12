package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeCountMigrationResumesWithoutStartupHistoryScan(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 64<<20)
			path := filepath.Join(t.TempDir(), "db")
			l, err := Create(path, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			owner := m.Owners[0]
			ctx := context.Background()
			for start := 0; start < 300; start += 100 {
				var rows []Pending
				for i := start; i < start+100; i++ {
					state := "pending"
					var terminal int64
					if i%2 != 0 {
						state = "completed"
						terminal = 123
					}
					row, err := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: frontiermodel.Candidate{Request: message.FetcherRequest{URI: fmt.Sprintf("https://example.com/%d", i)}, State: state, Terminal: terminal, Sequence: int64(i + 1)}})
					if err != nil {
						t.Fatal(err)
					}
					rows = append(rows, row)
				}
				if err = l.WithOwner(owner, func(e Engine) error { return (HotCold{e}).Apply(ctx, rows) }); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = l.NativeCountSnapshot(ctx); !errors.Is(err, ErrNotFound) {
				t.Fatal("unbuilt counters were presented as ready", err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			if err = l.RebuildNativeCounts(cancelled, owner, func(counts NativeCounts) {
				if counts.Retained == 128 {
					cancel()
				}
			}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.RebuildNativeCounts(ctx, owner, nil); err != nil {
				t.Fatal(err)
			}
			counts, err := l.NativeCountSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(counts) != 1 || counts[0].Retained != 300 || counts[0].Active != 150 || counts[0].Pending != 150 || counts[0].Terminal != 150 {
				t.Fatal("migration double-counted a replayed pass", counts)
			}
			// An ordinary mutation changes counts and head state in the same batch.
			p, err := (HotCold{l.shards[0].engine}).Load(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			record, err := CandidateFromPending(p)
			if err != nil {
				t.Fatal(err)
			}
			before, _ := CandidateDigest(record)
			record.Candidate.State = "reserved"
			if _, err = l.ApplyCandidateBatch(ctx, owner, "reserve-after-migration", []CandidateChange{{before, record}}, func(f func() error) error { return f() }); err != nil {
				t.Fatal(err)
			}
			counts, err = l.NativeCountSnapshot(ctx)
			if err != nil || counts[0].Pending != 149 || counts[0].Reserved != 1 || counts[0].Active != 150 {
				t.Fatal("mutation did not update counters", counts, err)
			}
		})
	}
}
