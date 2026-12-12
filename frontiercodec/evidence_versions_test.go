package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func versionFixture(t *testing.T, kind string) (*Lab, Owner) {
	t.Helper()
	m, _ := NewManifest(kind, strings.Repeat("a", 64), 2, 32<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	if err = l.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	if err = l.EnableEvidenceReadVersions(); err != nil {
		t.Fatal(err)
	}
	return l, m.Owners[0]
}

func TestEvidenceVersionsValidateMissingRangesAndRelease(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			l, owner := versionFixture(t, kind)
			ctx := context.Background()
			p := l.prepareEvidence(owner)
			p.enableVersionReads()
			defer p.Close()
			key := []byte("repeated/page/synthetic")
			if _, err := p.Get(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			prefix := []byte("repeated/band/synthetic/")
			if _, err := p.Scan(ctx, prefix, nil, 128); err != nil {
				t.Fatal(err)
			}
			op, err := p.plan("read", nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, read := range op.Reads {
				if read.GuardVersion == nil {
					t.Fatal("missing version guard")
				}
				// A nil reader proves validation uses the retained logical version,
				// rather than another point lookup or scan of the database.
				if err = l.validatePreparedRead(ctx, nil, read); err != nil {
					t.Fatal(err)
				}
			}
			if err = l.validateEvidenceReads(ctx, op); err != nil {
				t.Fatal(err)
			}
			write := checkedOperation{ID: "create", Refs: []string{"https://safe.test/"}, Coordinator: owner, Parts: []ShardOperation{{Owner: owner, Mutations: []Mutation{{Record: Record{key, []byte("metadata")}}}}}}
			if err = l.commitCheckedOperation(ctx, write, checkedPolicy(t)); err != nil {
				t.Fatal(err)
			}
			if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrReadChanged) {
				t.Fatal("missing creation accepted", err)
			}
			p.Close()
			if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrReadChanged) {
				t.Fatal("released lease reused", err)
			}
			l.operationMu.Lock()
			n := len(l.evidenceKeys)
			l.operationMu.Unlock()
			if n != 0 {
				t.Fatal("guard leak", n)
			}
		})
	}
}

func TestEvidenceVersionSnapshotsAreFreshPerGuard(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			l, owner := versionFixture(t, kind)
			ctx := context.Background()
			p := l.prepareEvidence(owner)
			p.enableVersionReads()
			defer p.Close()
			if _, err := p.Get(ctx, []byte("repeated/coverage/first")); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			key := []byte("repeated/coverage/second")
			op := checkedOperation{ID: "second", Refs: []string{"https://safe.test/"}, Coordinator: owner, Parts: []ShardOperation{{Owner: owner, Mutations: []Mutation{{Record: Record{key, []byte("new")}}}}}}
			if err := l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
				t.Fatal(err)
			}
			// Reusing the first guard's shard snapshot here would return stale data
			// paired with the second guard's current version, an invalid read fence.
			if got, err := p.Get(ctx, key); err != nil || string(got) != "new" {
				t.Fatal("stale shard snapshot", string(got), err)
			}
			read, err := p.plan("fresh", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.validateEvidenceReads(ctx, read); err != nil {
				t.Fatal(err)
			}
			if err = l.WithOwner(owner, func(e Engine) error { return e.Commit(ctx, []Mutation{{Record: Record{key, []byte("new")}}}) }); err != nil {
				t.Fatal(err)
			}
			if err = l.validateEvidenceReads(ctx, read); !errors.Is(err, ErrReadChanged) {
				t.Fatal("administrative generation accepted", err)
			}
		})
	}
}

func TestEvidenceVersionsMovementDrainsWithoutBlockingCheckedWriters(t *testing.T) {
	l, owner := versionFixture(t, "badger")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := l.prepareEvidence(owner)
	p.enableVersionReads()
	defer p.Close()
	if _, err := p.Get(ctx, []byte("repeated/coverage/first")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	moved := make(chan error, 1)
	go func() { _, _, err := l.MoveShard(ctx, owner); moved <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		s := l.shards[owner.Shard]
		s.preparationMu.Lock()
		draining := s.preparationDraining
		s.preparationMu.Unlock()
		if draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("movement did not drain")
		}
		time.Sleep(time.Millisecond)
	}
	// Movement must not queue an exclusive owner lock while this preparation
	// can still need another guard held by a checked writer on the same shard.
	written := make(chan error, 1)
	key := []byte("repeated/coverage/second")
	go func() {
		written <- l.commitCheckedOperation(ctx, checkedOperation{ID: "during-drain", Refs: []string{"https://safe.test/"}, Coordinator: owner, Parts: []ShardOperation{{Owner: owner, Mutations: []Mutation{{Record: Record{key, []byte("new")}}}}}}, checkedPolicy(t))
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("writer blocked by movement drain")
	}
	if got, err := p.Get(ctx, key); err != nil || string(got) != "new" {
		t.Fatal(string(got), err)
	}
	op, err := p.plan("before-move", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-moved; err != nil {
		t.Fatal(err)
	}
	if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrStaleOwner) {
		t.Fatal("moved owner accepted", err)
	}
}

func TestEvidenceVersionGuardCapAndExhaustionFailClosed(t *testing.T) {
	l, owner := versionFixture(t, "pebble")
	ctx := context.Background()
	l.evidenceKeys = map[string]*evidenceKeyLock{}
	for i := 0; i < maximumEvidenceReadGuards; i++ {
		l.evidenceKeys[string(rune(i))] = &evidenceKeyLock{references: 1}
	}
	p := l.prepareEvidence(owner)
	p.enableVersionReads()
	if _, err := p.Get(ctx, []byte("repeated/page/bounded")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	op, err := p.plan("bounded", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(op.Reads) != 1 || op.Reads[0].GuardVersion != nil {
		t.Fatal("cap did not use exact fallback")
	}
	p.Close()
	l.evidenceKeys = nil
	p = l.prepareEvidence(owner)
	p.enableVersionReads()
	defer p.Close()
	if _, err = p.Get(ctx, []byte("repeated/page/exhaust")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	op, err = p.plan("exhaust", nil)
	if err != nil {
		t.Fatal(err)
	}
	op.Reads[0].GuardVersion.lock.exhausted.Store(true)
	if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrReadChanged) {
		t.Fatal("exhausted guard accepted", err)
	}
}

func TestEvidenceVersionsRejectStructuralRangePhantomsAcrossShards(t *testing.T) {
	l, owner := versionFixture(t, "badger")
	ctx := context.Background()
	p := l.prepareEvidence(owner)
	p.enableVersionReads()
	defer p.Close()
	prefix := []byte("trap/band/synthetic/")
	if rows, err := p.Scan(ctx, prefix, nil, 128); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	op, err := p.plan("range", nil)
	if err != nil {
		t.Fatal(err)
	}
	other := l.manifest.Owners[1]
	change := checkedOperation{ID: "phantom", Refs: []string{"https://safe.test/"}, Coordinator: other, Parts: []ShardOperation{{Owner: other, Mutations: []Mutation{{Record: Record{[]byte("trap/band/synthetic/member"), []byte("metadata")}}}}}}
	if err = l.commitCheckedOperation(ctx, change, checkedPolicy(t)); err != nil {
		t.Fatal(err)
	}
	if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrReadChanged) {
		t.Fatal("range phantom accepted", err)
	}
}

func TestEvidenceVersionsCancelledMovementRetainsOwner(t *testing.T) {
	l, owner := versionFixture(t, "pebble")
	ctx := context.Background()
	p := l.prepareEvidence(owner)
	p.enableVersionReads()
	defer p.Close()
	key := []byte("repeated/coverage/cancellation")
	if _, err := p.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := l.MoveShard(cancelled, owner); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled movement", err)
	}
	s := l.shards[owner.Shard]
	s.preparationMu.Lock()
	draining := s.preparationDraining
	s.preparationMu.Unlock()
	if draining {
		t.Fatal("cancelled move retained admission fence")
	}
	read, err := p.plan("after-cancel", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.validateEvidenceReads(ctx, read); err != nil {
		t.Fatal("cancelled movement changed owner", err)
	}
}
