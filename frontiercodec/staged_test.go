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

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func allowStage(_ []message.FetcherRequest, commit func() error) error { return commit() }

func stageEvents() []StagedEvent {
	source := identityFixture("https://source.example.org/from", 100)
	scope := identityFixture("https://target.example.com/", 200)
	var events []StagedEvent
	for i := 0; i < 12; i++ {
		target := identityFixture(fmt.Sprintf("https://host%d.example%d.com/path", i%3, i%3), int64(300+i%3))
		r := message.FetcherRequest{URI: target.URI, Origin: source.URI, ScopeRoot: scope.URI, Attempt: 2, QueuedAt: 1<<54 + 3, RequestID: types.UUID("delivery"), FrontierGeneration: types.UUID("generation"), Host: "preserved-host", Protocol: types.ProtocolHTTP, Hops: i % 2, Depth: i + 1}
		events = append(events, StagedEvent{uint8(i), target, source, scope, 1<<54 + 3, i%2 == 0, r})
	}
	return events
}

func TestStagedChunkExactReplayAcrossShardsAndRestart(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		for _, shards := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", kind, shards), func(t *testing.T) {
				m, _ := NewManifest(kind, strings.Repeat("a", 64), shards, 64<<20)
				path := filepath.Join(t.TempDir(), "db")
				l, err := Create(path, m)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { l.Close() }()
				ctx := context.Background()
				want := stageEvents()
				parts, err := l.StageChunk(ctx, "receipt", "example.org", want, allowStage)
				if err != nil || len(parts) == 0 {
					t.Fatal(parts, err)
				}
				verify := func() {
					t.Helper()
					var got []StagedEvent
					for _, part := range parts {
						rows, err := l.LoadStageChunk(ctx, l.manifest.Owners[part.Shard], "receipt")
						if err != nil {
							t.Fatal(err)
						}
						got = append(got, rows...)
					}
					sort.Slice(got, func(i, j int) bool { return got[i].Position < got[j].Position })
					if !reflect.DeepEqual(got, want) {
						t.Fatal("chunk changed requests, positions, paths or provenance")
					}
				}
				verify()
				if err = l.Close(); err != nil {
					t.Fatal(err)
				}
				l, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
				verify()
				parts, err = l.StageChunk(ctx, "receipt", "example.org", want, allowStage)
				if err != nil {
					t.Fatal(err)
				}
				for _, part := range parts {
					if !part.Replayed {
						t.Fatal("replay rewrote receipt", part)
					}
				}
				changed := append([]StagedEvent(nil), want...)
				changed[0].Request.Depth--
				if _, err = l.StageChunk(ctx, "receipt", "example.org", changed, allowStage); err == nil {
					t.Fatal("changed path accepted")
				}
				// Changed retries cannot escape validation by choosing another site.
				changed = append([]StagedEvent(nil), want[:1]...)
				changed[0].Target = identityFixture("https://unrelated.test/new", 900)
				changed[0].Request.URI = changed[0].Target.URI
				if _, err = l.StageChunk(ctx, "receipt", "example.org", changed, allowStage); err == nil {
					t.Fatal("rerouted changed replay accepted")
				}
			})
		}
	}
}

func TestStagedChunkPartialCommitAndLateProtection(t *testing.T) {
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 4, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx := context.Background()
	events := stageEvents()
	checks := 0
	blocked := errors.New("synthetic late block")
	fence := func(_ []message.FetcherRequest, commit func() error) error {
		checks++
		// Validation, identity preparation, then atomic delivery commit.
		if checks == 3 {
			return blocked
		}
		return commit()
	}
	parts, err := l.StageChunk(ctx, "partial", "example.org", events, fence)
	if !errors.Is(err, blocked) || len(parts) != 0 {
		t.Fatal("late block did not expose exact partial coverage", parts, checks, err)
	}
	parts, err = l.StageChunk(ctx, "partial", "example.org", events, allowStage)
	if err != nil {
		t.Fatal(err)
	}
	replayed := 0
	for _, part := range parts {
		if part.Replayed {
			replayed++
		}
	}
	if replayed != 0 {
		t.Fatal("partial replay repeated committed effects", parts)
	}
	before, err := Walk(ctx, l.shards[0].engine, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.StageChunk(ctx, "blocked", "example.org", events, func([]message.FetcherRequest, func() error) error { return blocked }); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	after, err := Walk(ctx, l.shards[0].engine, nil)
	if err != nil || after != before {
		t.Fatal("prefetch block wrote state", before, after, err)
	}
}

func TestStagedEffectsCommitWithReceiptAndCannotResurrect(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 64<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx := context.Background()
			events := stageEvents()
			if _, err = l.StageChunk(ctx, "receipt", "example.org", events, allowStage); err != nil {
				t.Fatal(err)
			}
			owner := m.Owners[0]
			effects := []Mutation{{Record: Record{[]byte("test/durable-effect"), []byte("first")}}}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "first", []uint8{0, 1}, effects); err != nil {
				t.Fatal(err)
			}
			rows, err := l.LoadStageChunk(ctx, owner, "receipt")
			if err != nil || len(rows) != 10 {
				t.Fatal("acknowledged work returned", len(rows), err)
			}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "first", []uint8{1, 0}, effects); err != nil {
				t.Fatal("idempotent retry failed", err)
			}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "other", []uint8{1}, effects); err == nil {
				t.Fatal("duplicate transfer accepted")
			}
			engine := l.shards[0].engine
			l.shards[0].engine = &faultFamilyEngine{Engine: engine, remaining: 0}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "second", []uint8{2}, []Mutation{{Record: Record{[]byte("test/not-committed"), []byte("failed")}}}); err == nil {
				t.Fatal("fault not propagated")
			}
			l.shards[0].engine = engine
			if _, err = engine.Get(ctx, []byte("test/not-committed")); !errors.Is(err, ErrNotFound) {
				t.Fatal("partial effect exposed", err)
			}
			rows, err = l.LoadStageChunk(ctx, owner, "receipt")
			if err != nil || len(rows) != 10 {
				t.Fatal("failed write acknowledged work", len(rows), err)
			}
			var positions []uint8
			for _, row := range rows {
				positions = append(positions, row.Position)
			}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "rest", positions, nil); err != nil {
				t.Fatal(err)
			}
			if _, err = l.LoadStageChunk(ctx, owner, "receipt"); !errors.Is(err, ErrNotFound) {
				t.Fatal("completed chunk retained", err)
			}
			if _, err = l.StageChunk(ctx, "receipt", "example.org", events, allowStage); err != nil {
				t.Fatal(err)
			}
			if _, err = l.LoadStageChunk(ctx, owner, "receipt"); !errors.Is(err, ErrNotFound) {
				t.Fatal("replay resurrected completed chunk", err)
			}
			if err = l.CommitStagedEffects(ctx, owner, "receipt", "rest", positions, nil); err != nil {
				t.Fatal("completed receipt lost replay", err)
			}
		})
	}
}
