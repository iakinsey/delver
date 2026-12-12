package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type failCommit struct {
	Engine
	fail bool
}

func (e *failCommit) Commit(ctx context.Context, m []Mutation) error {
	if e.fail {
		return errors.New("injected durable commit failure")
	}
	return e.Engine.Commit(ctx, m)
}
func TestOperationPartialReplaySurvivesMovement(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			m, err := NewManifest(kind, strings.Repeat("b", 64), 2, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			s, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := context.Background()
			parts := []ShardOperation{{m.Owners[0], []Mutation{{Record: Record{[]byte("a"), []byte("1")}}}}, {m.Owners[1], []Mutation{{Record: Record{[]byte("b"), []byte("2")}}}}}
			failed := &failCommit{Engine: s.shards[1].engine, fail: true}
			s.shards[1].engine = failed
			results, err := s.CommitOperation(ctx, "delivery/1", parts)
			if err == nil || len(results) != 1 {
				t.Fatalf("partial durable result: %+v %v", results, err)
			}
			failed.fail = false
			s.shards[1].engine = failed.Engine
			next, _, err := s.MoveShard(ctx, m.Owners[0])
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.CommitOperation(ctx, "delivery/1", parts); err != ErrStaleOwner {
				t.Fatalf("stale replay accepted: %v", err)
			}
			parts[0].Owner = next
			results, err = s.CommitOperation(ctx, "delivery/1", parts)
			if err != nil || len(results) != 2 || !results[0].Replayed || results[1].Replayed {
				t.Fatalf("recovery results: %+v %v", results, err)
			}
			parts[0].Mutations[0].Value = []byte("changed")
			if _, err = s.CommitOperation(ctx, "delivery/1", parts); err == nil {
				t.Fatal("changed replay accepted")
			}
		})
	}
}
