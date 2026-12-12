package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func selectionFixture(t *testing.T, kind string, shards, count int) (*Lab, []Pending) {
	t.Helper()
	m, err := NewManifest(kind, strings.Repeat("a", 64), shards, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Create(filepath.Join(t.TempDir(), "frontier"), m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	groups := make([][]Pending, shards)
	var rows []Pending
	for i := 1; i <= count; i++ {
		site := fmt.Sprintf("site-%04d.example", (i-1)/3)
		origin := fmt.Sprintf("https://sibling-%d.%s", i%3, site)
		row := Pending{ID: int64(i), URI: origin + "/", Origin: origin, Site: site, Generation: "g", Queued: true, Orders: map[string][]byte{"b": number(uint64(i)), "d": number(uint64(count + 1 - i))}, Payload: []byte(`{"state":"pending"}`)}
		owner, err := m.RouteCanonicalSite(site)
		if err != nil {
			t.Fatal(err)
		}
		groups[owner.Shard] = append(groups[owner.Shard], row)
		rows = append(rows, row)
	}
	for i, group := range groups {
		for len(group) > 0 {
			// Each URL writes several indexes; match the worker admission
			// batch rather than exceeding the smallest eight-shard transaction.
			n := min(32, len(group))
			batch := group[:n]
			if err := l.WithOwner(m.Owners[i], func(e Engine) error { return (HotCold{e}).Apply(context.Background(), batch) }); err != nil {
				t.Fatal(err)
			}
			group = group[n:]
		}
	}
	return l, rows
}

func TestShardHeadMergeBoundsBusyPrefixesAndPreservesGlobalOrder(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		for _, shards := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", kind, shards), func(t *testing.T) {
				l, rows := selectionFixture(t, kind, shards, 300)
				for _, strategy := range []string{"b", "d"} {
					scan, err := l.StartHeadScan(0, strategy)
					if err != nil {
						t.Fatal(err)
					}
					var ids []int64
					visited := 0
					for pass := 0; pass < 10; pass++ {
						selected, err := l.SelectHeadPass(context.Background(), scan, 7, func(origin string) bool {
							// Siblings share ownership, but retain independent admission.
							return strings.Contains(origin, "sibling-1.")
						})
						if err != nil {
							t.Fatal(err)
						}
						if selected.Examined > 128 || len(selected.Heads) > 7 {
							t.Fatal("multiplied global budget", selected)
						}
						visited += selected.Examined
						for _, head := range selected.Heads {
							ids = append(ids, head.Head.ID)
						}
						scan = selected.Next
						if selected.End {
							break
						}
					}
					// Seven selected per pass needs fifteen passes to consume 100.
					for len(ids) < 100 {
						selected, err := l.SelectHeadPass(context.Background(), scan, 128, func(origin string) bool { return strings.Contains(origin, "sibling-1.") })
						if err != nil {
							t.Fatal(err)
						}
						visited += selected.Examined
						for _, head := range selected.Heads {
							ids = append(ids, head.Head.ID)
						}
						scan = selected.Next
						if selected.End {
							break
						}
					}
					if len(ids) != 100 || visited != len(rows) {
						t.Fatalf("lost heads: selected=%d visited=%d", len(ids), visited)
					}
					for i, id := range ids {
						want := int64(1 + 3*i)
						if strategy == "d" {
							want = int64(298 - 3*i)
						}
						if id != want {
							t.Fatalf("%s ordering at %d: got %d want %d", strategy, i, id, want)
						}
					}
				}
				scan, _ := l.StartHeadScan(0, "b")
				selected, err := l.SelectHeadPass(context.Background(), scan, 128, func(string) bool { return false })
				if err != nil || selected.Examined != 128 || selected.End {
					t.Fatal("unbounded blocked prefix", selected, err)
				}
				// New admission epoch must revisit formerly blocked early work.
				scan, _ = l.StartHeadScan(0, "b")
				selected, err = l.SelectHeadPass(context.Background(), scan, 1, func(string) bool { return true })
				if err != nil || len(selected.Heads) != 1 || selected.Heads[0].Head.ID != 1 {
					t.Fatal(selected, err)
				}
			})
		}
	}
}

func TestShardHeadMergeDeletedCursorWriterWaitAndMovement(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			l, rows := selectionFixture(t, kind, 4, 20)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			scan, _ := l.StartHeadScan(0, "b")
			first, err := l.SelectHeadPass(ctx, scan, 1, func(string) bool { return true })
			if err != nil || len(first.Heads) != 1 {
				t.Fatal(first, err)
			}
			owner := first.Heads[0].Owner
			rows[0].Queued = false
			if err = l.WithOwner(owner, func(e Engine) error { return (HotCold{e}).Apply(ctx, rows[:1]) }); err != nil {
				t.Fatal(err)
			}
			next, err := l.SelectHeadPass(ctx, first.Next, 1, func(string) bool { return true })
			if err != nil || len(next.Heads) != 1 || next.Heads[0].Head.ID != 2 {
				t.Fatal("deleted seek cursor skipped work", next, err)
			}
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				done <- l.WithOwner(owner, func(e Engine) error { close(entered); <-release; return nil })
			}()
			<-entered
			_, err = l.SelectHeadPass(ctx, scan, 1, func(string) bool { return true })
			close(release)
			if err != nil {
				t.Fatal("selection waited for shard writer", err)
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			if _, _, err = l.MoveShard(ctx, owner); err != nil {
				t.Fatal(err)
			}
			if _, err = l.SelectHeadPass(ctx, next.Next, 1, func(string) bool { return true }); err != ErrStaleOwner {
				t.Fatal("old cursor survived ownership movement", err)
			}
			scan, _ = l.StartHeadScan(0, "b")
			if _, err = l.SelectHeadPass(ctx, scan, 1, func(string) bool { return true }); err != nil {
				t.Fatal(err)
			}
		})
	}
}
