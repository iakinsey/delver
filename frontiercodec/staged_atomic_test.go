package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

type countedStageEngine struct {
	Engine
	commits         atomic.Int64
	failAfterCommit bool
}

func (e *countedStageEngine) Commit(ctx context.Context, rows []Mutation) error {
	if err := e.Engine.Commit(ctx, rows); err != nil {
		return err
	}
	e.commits.Add(1)
	if e.failAfterCommit {
		e.failAfterCommit = false
		return errors.New("synthetic uncertain sync result")
	}
	return nil
}
func (e *countedStageEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func TestStagedLocalIdentitiesAndReceiptShareOneCommit(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 4, 64<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			owner, _ := m.RouteCanonicalSite("example.com")
			wrapped := &countedStageEngine{Engine: l.shards[owner.Shard].engine}
			l.shards[owner.Shard].engine = wrapped
			ctx := context.Background()
			build := func(raw string) []StagedEvent {
				target := identityFixture(raw, 0)
				source := identityFixture("https://source.example.com/from", 0)
				return []StagedEvent{{Position: 0, Target: target, Source: source, Request: message.FetcherRequest{URI: target.URI, Origin: source.URI}}}
			}
			first := build("https://target.example.com/first")
			if _, err = l.StageChunk(ctx, "first", "example.com", first, allowStage); err != nil {
				t.Fatal(err)
			}
			if wrapped.commits.Load() != 1 {
				t.Fatal("range allocation, cold identities and receipt were split", wrapped.commits.Load())
			}
			wrapped.failAfterCommit = true
			if _, err = l.StageChunk(ctx, "uncertain", "example.com", build("https://target.example.com/second"), allowStage); err == nil {
				t.Fatal("uncertain commit not surfaced")
			}
			parts, err := l.StageChunk(ctx, "uncertain", "example.com", build("https://target.example.com/second"), allowStage)
			if err != nil || len(parts) != 1 || !parts[0].Replayed {
				t.Fatal("uncertain commit was not idempotent", parts, err)
			}
			second, err := l.LoadStageChunk(ctx, owner, "uncertain")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = l.StageChunk(ctx, "third", "example.com", build("https://target.example.com/third"), allowStage); err != nil {
				t.Fatal("cached allocation reused an exposed ID", err)
			}
			third, err := l.LoadStageChunk(ctx, owner, "third")
			if err != nil || third[0].Target.ID == second[0].Target.ID {
				t.Fatal("identity reused", err)
			}
			if _, err = l.StageChunk(ctx, "first", "unrelated.test", first, allowStage); err == nil {
				t.Fatal("receipt moved to a different site on replay")
			}
			l.operationMu.Lock()
			remaining := len(l.operations)
			l.operationMu.Unlock()
			if remaining != 0 {
				t.Fatal("operation lock retained completed IDs", remaining)
			}
		})
	}
}

func TestSQLiteColocatedStageRejectsUnsupportedAdapter(t *testing.T) {
	m, _ := NewManifest("sqlite", strings.Repeat("a", 64), 1, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err = l.StageChunk(context.Background(), "unsupported", "example.org", stageEvents(), allowStage); err == nil {
		t.Fatal("used KV staging for normalized SQLite")
	}
	proof, err := Walk(context.Background(), l.shards[0].engine, nil)
	if err != nil || proof.Records != 0 {
		t.Fatal("unsupported adapter wrote data", proof, err)
	}
}

func TestStagedAcknowledgmentAndCursorShareUncertainCommit(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 2, 32<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			owner, _ := m.RouteCanonicalSite("example.org")
			if _, err = l.StageChunk(ctx, "cursor-test", "example.org", stageEvents(), allowStage); err != nil {
				t.Fatal(err)
			}
			wrapped := &countedStageEngine{Engine: l.shards[owner.Shard].engine, failAfterCommit: true}
			l.shards[owner.Shard].engine = wrapped
			cursor := stageKey("cursor-test")
			if _, err = l.acknowledgeStagedCursor(ctx, owner, "cursor-test", "cursor-v1", []uint8{0}, cursor); err == nil {
				t.Fatal("uncertain commit hidden")
			}
			before := wrapped.commits.Load()
			n, err := l.acknowledgeStagedCursor(ctx, owner, "cursor-test", "cursor-v1", []uint8{0}, cursor)
			if err != nil || n != 0 || wrapped.commits.Load() != before {
				t.Fatal("replayed cursor acknowledgment committed twice", n, err)
			}
			raw, err := wrapped.Get(ctx, []byte("native/stage-cursor"))
			if err != nil || string(raw) != string(cursor) {
				t.Fatal("cursor not committed with acknowledgment", raw, err)
			}
			events, err := l.LoadStageChunk(ctx, owner, "cursor-test")
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Position == 0 {
					t.Fatal("acknowledgment missing while cursor committed")
				}
			}
			if _, err = l.acknowledgeStagedCursor(ctx, owner, "cursor-test", "wrong", []uint8{1}, stageKey("another")); err == nil {
				t.Fatal("accepted cursor belonging to another chunk")
			}
		})
	}
}
