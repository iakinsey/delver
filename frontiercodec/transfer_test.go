package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShardMovePreservesRecordsAndFencesOwner(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			m, err := NewManifest(kind, fmt.Sprintf("%x", sha256.Sum256(nil)), 2, 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), "lab")
			lab, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer lab.Close()
			owner := m.Owners[0]
			ctx := context.Background()
			var changes []Mutation
			for i := 0; i < 300; i++ {
				changes = append(changes, Mutation{Record: Record{[]byte(fmt.Sprintf("pending/%04d", i)), []byte(fmt.Sprintf("generation-%d", i))}})
			}
			if err = lab.Commit(ctx, owner, changes); err != nil {
				t.Fatal(err)
			}
			var before TransferProof
			err = lab.WithOwner(owner, func(e Engine) error { var e2 error; before, e2 = Walk(ctx, e, nil); return e2 })
			if err != nil {
				t.Fatal(err)
			}
			next, proof, err := lab.MoveShard(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if before != proof || proof.Records != 300 || next.Epoch != 2 {
				t.Fatal(before, proof, next)
			}
			if err = lab.Commit(ctx, owner, changes[:1]); err != ErrStaleOwner {
				t.Fatal("stale owner accepted", err)
			}
			if err = lab.Commit(ctx, next, changes[:1]); err != nil {
				t.Fatal(err)
			}
			if err = lab.Commit(ctx, m.Owners[1], changes[:1]); err != nil {
				t.Fatal("independent shard unavailable", err)
			}
			raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			var published Manifest
			if err = json.Unmarshal(raw, &published); err != nil {
				t.Fatal(err)
			}
			if published.Owners[0] != next {
				t.Fatal("new epoch not durable")
			}
			if _, err = Open(root); err == nil {
				t.Fatal("second owner opened active laboratory")
			}
			if err = lab.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err = reopened.Commit(ctx, owner, changes[:1]); err != ErrStaleOwner {
				t.Fatal("reopened stale owner accepted", err)
			}
			if err = reopened.WithOwner(next, func(e Engine) error {
				after, e2 := Walk(ctx, e, nil)
				if e2 == nil && after != proof {
					return fmt.Errorf("moved state differs")
				}
				return e2
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCancelledMoveLeavesOriginalAuthoritative(t *testing.T) {
	m, _ := NewManifest("sqlite", fmt.Sprintf("%x", sha256.Sum256(nil)), 1, 64<<20)
	lab, err := Create(filepath.Join(t.TempDir(), "lab"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err = lab.MoveShard(ctx, m.Owners[0]); err == nil {
		t.Fatal("cancelled movement accepted")
	}
	if err = lab.Commit(context.Background(), m.Owners[0], []Mutation{{Record: Record{[]byte("a"), []byte("b")}}}); err != nil {
		t.Fatal(err)
	}
}

type heldCloseEngine struct {
	Engine
	entered chan struct{}
	release chan struct{}
}

func (e *heldCloseEngine) Close() error { close(e.entered); <-e.release; return e.Engine.Close() }

func TestShardMovementRetirementDoesNotBlockIndependentOwnership(t *testing.T) {
	s := workerStoreFixture(t, 2, 32, 32)
	l := s.lab
	old := l.shards[0].engine
	held := &heldCloseEngine{Engine: old, entered: make(chan struct{}), release: make(chan struct{})}
	l.shards[0].engine = held
	moved := make(chan error, 1)
	go func() { _, _, err := l.MoveShard(context.Background(), l.manifest.Owners[0]); moved <- err }()
	<-held.entered
	done := make(chan error, 1)
	go func() {
		l.manifestMu.Lock()
		owner := l.manifest.Owners[1]
		l.manifestMu.Unlock()
		done <- l.Commit(context.Background(), owner, []Mutation{{Record: Record{[]byte("unrelated"), []byte("durable")}}})
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(time.Second):
		err = fmt.Errorf("unrelated shard blocked by retired handle close")
	}
	close(held.release)
	if moveErr := <-moved; moveErr != nil {
		t.Fatal(moveErr)
	}
	if err != nil {
		t.Fatal(err)
	}
}
