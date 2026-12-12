package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/types/message"
)

func TestCandidateBatchCommitsHeadsAndReplayAtomically(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		for _, shards := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", kind, shards), func(t *testing.T) {
				m, _ := NewManifest(kind, strings.Repeat("a", 64), shards, 64<<20)
				l, err := Create(filepath.Join(t.TempDir(), "db"), m)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				ctx := context.Background()
				owner, err := m.RouteCanonicalSite("example.com")
				if err != nil {
					t.Fatal(err)
				}
				c := CandidateRecord{ID: 1<<54 + 3, Candidate: frontiermodel.Candidate{Request: message.FetcherRequest{URI: "https://sibling.example.com/p", Depth: 3, Hops: 1, FrontierGeneration: "g", RequestID: "r"}, Sequence: 42, Discovered: 123, State: "pending", Origins: []int64{1<<54 + 7}}}
				first := []CandidateChange{{Before: "missing", After: c}}
				if replayed, err := l.ApplyCandidateBatch(ctx, owner, "admit", first, func(f func() error) error { return f() }); err != nil || replayed {
					t.Fatal(replayed, err)
				}
				if replayed, err := l.ApplyCandidateBatch(ctx, owner, "admit", first, func(f func() error) error { return f() }); err != nil || !replayed {
					t.Fatal(replayed, err)
				}
				before, err := CandidateDigest(c)
				if err != nil {
					t.Fatal(err)
				}
				reserved := c
				reserved.Candidate.State = "reserved"
				engine := l.shards[owner.Shard].engine
				l.shards[owner.Shard].engine = &faultFamilyEngine{Engine: engine, remaining: 0}
				if _, err = l.ApplyCandidateBatch(ctx, owner, "reserve", []CandidateChange{{before, reserved}}, func(f func() error) error { return f() }); err == nil {
					t.Fatal("fault not reported")
				}
				l.shards[owner.Shard].engine = engine
				loaded, err := (HotCold{engine}).Load(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				actual, err := CandidateFromPending(loaded)
				if err != nil || !reflect.DeepEqual(actual, c) {
					t.Fatal("failed commit changed candidate", err)
				}
				if _, err = l.ApplyCandidateBatch(ctx, owner, "reserve", []CandidateChange{{before, reserved}}, func(f func() error) error { return f() }); err != nil {
					t.Fatal(err)
				}
				scan, _ := l.StartHeadScan(0, "b")
				selected, err := l.SelectHeadPass(ctx, scan, 1, func(string) bool { return true })
				if err != nil || len(selected.Heads) != 0 {
					t.Fatal("reserved URL remained ready", selected, err)
				}
				// A pre-reservation hint cannot overwrite later state, even with the
				// same generation and traversal sequence.
				if _, err = l.ApplyCandidateBatch(ctx, owner, "stale", []CandidateChange{{before, c}}, func(f func() error) error { return f() }); err == nil {
					t.Fatal("stale state overwrote reservation")
				}
				blocked := errors.New("synthetic protection fence")
				if _, err = l.ApplyCandidateBatch(ctx, owner, "blocked", first, func(func() error) error { return blocked }); !errors.Is(err, blocked) {
					t.Fatal(err)
				}
			})
		}
	}
}
