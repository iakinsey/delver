package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type checkedParallelGate struct {
	Engine
	entered  chan int
	release  chan struct{}
	finished chan struct{}
	shard    int
	fail     error
}

func (e *checkedParallelGate) Commit(ctx context.Context, rows []Mutation) error {
	e.entered <- e.shard
	<-e.release
	defer close(e.finished)
	if e.fail != nil {
		return e.fail
	}
	return e.Engine.Commit(ctx, rows)
}

func TestCheckedIndependentShardsCommitConcurrentlyAndWaitBeforeAck(t *testing.T) {
	for _, engine := range []string{"badger", "pebble", "sqlite"} {
		for _, fail := range []bool{false, true} {
			t.Run(engine+map[bool]string{false: "/success", true: "/partial-failure"}[fail], func(t *testing.T) {
				ctx := context.Background()
				root := filepath.Join(t.TempDir(), "db")
				m, _ := NewManifest(engine, strings.Repeat("9", 64), 4, 64<<20)
				lab, err := Create(root, m)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { lab.Close() }()
				// Isolate the experimental fanout protocol; ordinary ownership keeps
				// the original serial path until a candidate passes application gates.
				lab.concurrentEvidence.Store(true)
				entered := make(chan int, 2)
				injected := errors.New("synthetic independent shard failure")
				first := &checkedParallelGate{Engine: lab.shards[1].engine, entered: entered, release: make(chan struct{}), finished: make(chan struct{}), shard: 1}
				second := &checkedParallelGate{Engine: lab.shards[2].engine, entered: entered, release: make(chan struct{}), finished: make(chan struct{}), shard: 2}
				if fail {
					first.fail = injected
				}
				lab.shards[1].engine = first
				lab.shards[2].engine = second
				policy := checkedPolicy(t)
				operation := checkedOperation{ID: "parallel-completion", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("first"), []byte("one")}}}}, {Owner: m.Owners[2], Mutations: []Mutation{{Record: Record{[]byte("second"), []byte("two")}}}}}}
				done := make(chan error, 1)
				go func() { done <- lab.commitCheckedOperation(ctx, operation, policy) }()
				seen := map[int]bool{}
				for range 2 {
					select {
					case shard := <-entered:
						seen[shard] = true
					case <-time.After(3 * time.Second):
						close(first.release)
						close(second.release)
						<-done
						t.Fatal("independent shard commits serialized")
					}
				}
				if len(seen) != 2 {
					t.Fatal("duplicate physical owner")
				}
				close(first.release)
				<-first.finished
				select {
				case e := <-done:
					close(second.release)
					t.Fatal("acknowledged before remaining shard completed", e)
				default:
				}
				close(second.release)
				err = <-done
				if !fail {
					if err != nil {
						t.Fatal(err)
					}
				} else {
					if !errors.Is(err, injected) || !lab.fenced.Load() {
						t.Fatal("partial failure did not fence", err)
					}
					if _, err = lab.shards[0].engine.Get(ctx, func() []byte { _, key := checkedKeys(operation.ID); return key }()); err != ErrNotFound {
						t.Fatal("failed operation marked complete", err)
					}
				}
				lab.shards[1].engine = first.Engine
				lab.shards[2].engine = second.Engine
				if err = lab.Close(); err != nil {
					t.Fatal(err)
				}
				lab, err = Open(root)
				if err != nil {
					t.Fatal(err)
				}
				if err = lab.recoverCheckedOperations(ctx, policy); err != nil {
					t.Fatal(err)
				}
				if err = lab.commitCheckedOperation(ctx, operation, policy); err != nil {
					t.Fatal("idempotent replay failed", err)
				}
				for i, key := range []string{"first", "second"} {
					if _, err = lab.shards[i+1].engine.Get(ctx, []byte(key)); err != nil {
						t.Fatal("missing durable effect", key, err)
					}
				}
			})
		}
	}
}
