package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckedOperationRejectsStalePreparationAndReplaysAcrossMovement(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest(kind, strings.Repeat("d", 64), 2, 32<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("read"), []byte("old")}}}); err != nil {
				t.Fatal(err)
			}
			read := checkedRead{Owner: m.Owners[0], Key: []byte("read")}
			read.Digest, read.Missing, err = checkedReadDigest(ctx, l.shards[0].engine, read)
			if err != nil {
				t.Fatal(err)
			}
			op := checkedOperation{ID: "analysis-1", Coordinator: m.Owners[0], Reads: []checkedRead{read}, Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("result"), []byte("new")}}}}}}
			if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("read"), []byte("changed")}}}); err != nil {
				t.Fatal(err)
			}
			if err = checkedCommit(t, l, ctx, op); err != ErrReadChanged {
				t.Fatal("stale read accepted", err)
			}
			if _, err = l.shards[1].engine.Get(ctx, []byte("result")); err != ErrNotFound {
				t.Fatal("stale operation published", err)
			}
			op.Reads[0].Digest, op.Reads[0].Missing, err = checkedReadDigest(ctx, l.shards[0].engine, read)
			if err != nil {
				t.Fatal(err)
			}
			if err = checkedCommit(t, l, ctx, op); err != nil {
				t.Fatal(err)
			}
			next, _, err := l.MoveShard(ctx, m.Owners[1])
			if err != nil {
				t.Fatal(err)
			}
			op.Parts[0].Owner = next
			if err = checkedCommit(t, l, ctx, op); err != nil {
				t.Fatal("replay after movement", err)
			}
			op.Parts[0].Mutations[0].Value = []byte("different")
			if err = checkedCommit(t, l, ctx, op); err == nil {
				t.Fatal("changed replay accepted")
			}
		})
	}
}
func TestCheckedOperationRecoversPartialCommitsBeforeReopenReturns(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			root := filepath.Join(t.TempDir(), "db")
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 2, 32<<20)
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			failed := &failCommit{Engine: l.shards[1].engine, fail: true}
			l.shards[1].engine = failed
			op := checkedOperation{ID: "partial", Coordinator: m.Owners[0], Parts: []ShardOperation{
				{Owner: m.Owners[0], Mutations: []Mutation{{Record: Record{[]byte("site"), []byte("observation")}}}},
				{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("family"), []byte("measurement")}}}}}}
			if err = checkedCommit(t, l, ctx, op); err == nil {
				t.Fatal("fault missed")
			}
			if !l.fenced.Load() {
				t.Fatal("partial commit did not fence resource")
			}
			if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("forbidden"), []byte("later")}}}); err != ErrStaleOwner {
				t.Fatal("write after partial commit", err)
			}
			l.shards[1].engine = failed.Engine
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if !l.fenced.Load() {
				t.Fatal("reopen admitted before guarded recovery")
			}
			if err = l.recoverCheckedOperations(ctx, checkedPolicy(t)); err != nil {
				t.Fatal(err)
			}
			for shard, key := range []string{"site", "family"} {
				if _, err = l.shards[shard].engine.Get(ctx, []byte(key)); err != nil {
					t.Fatal("recovery missing effect", shard, err)
				}
			}
			intent, done := checkedKeys(op.ID)
			if _, err = l.shards[0].engine.Get(ctx, intent); err != ErrNotFound {
				t.Fatal("intent not retired", err)
			}
			if _, err = l.shards[0].engine.Get(ctx, done); err != nil {
				t.Fatal("completion absent", err)
			}
			if err = checkedCommit(t, l, ctx, op); err != nil {
				t.Fatal("recovered delivery replay", err)
			}
		})
	}
}
func TestCheckedOperationDoesNotSerializeIndependentShards(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("b", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.shards[0].write.Lock()
	done := make(chan error, 1)
	go func() {
		done <- checkedCommit(t, l, ctx, checkedOperation{ID: "independent", Coordinator: m.Owners[1], Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("independent"), []byte("yes")}}}}}})
	}()
	select {
	case err := <-done:
		l.shards[0].write.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		l.shards[0].write.Unlock()
		<-done
		t.Fatal("unrelated shard blocked commit")
	}
}
func TestCheckedOperationScanValidationAndCancellation(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("c", 64), 1, 16<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	read := checkedRead{Owner: m.Owners[0], Key: []byte("band/"), Limit: 64}
	read.Digest, read.Missing, err = checkedReadDigest(ctx, l.shards[0].engine, read)
	if err != nil {
		t.Fatal(err)
	}
	op := checkedOperation{ID: "scan", Coordinator: m.Owners[0], Reads: []checkedRead{read}, Parts: []ShardOperation{{Owner: m.Owners[0], Mutations: []Mutation{{Record: Record{[]byte("family"), []byte("measurement")}}}}}}
	if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("band/new"), []byte("true")}}}); err != nil {
		t.Fatal(err)
	}
	if err = checkedCommit(t, l, ctx, op); err != ErrReadChanged {
		t.Fatal("phantom band accepted", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	op.Reads = nil
	if err = checkedCommit(t, l, canceled, op); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored", err)
	}
	if l.fenced.Load() {
		t.Fatal("pre-intent cancellation fenced resource")
	}
}

func checkedPolicy(t *testing.T) *protection.Policy {
	t.Helper()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}
func checkedCommit(t *testing.T, l *Lab, ctx context.Context, op checkedOperation) error {
	t.Helper()
	if len(op.Refs) == 0 {
		op.Refs = []string{"https://safe.test/"}
	}
	return l.commitCheckedOperation(ctx, op, checkedPolicy(t))
}

func TestCheckedOperationRecoveryRespectsNewQuarantine(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "db")
	m, _ := NewManifest("pebble", strings.Repeat("e", 64), 2, 32<<20)
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	policy := checkedPolicy(t)
	op := checkedOperation{ID: "late-block", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("saved"), []byte("fingerprints")}}}}}}
	failed := &failCommit{Engine: l.shards[1].engine, fail: true}
	l.shards[1].engine = failed
	if err = l.commitCheckedOperation(ctx, op, policy); err == nil {
		t.Fatal("fault missed")
	}
	l.shards[1].engine = failed.Engine
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("https://safe.test/", "synthetic-fixture", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.recoverCheckedOperations(ctx, policy); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked recovery admitted", err)
	}
	if !l.fenced.Load() {
		t.Fatal("blocked recovery cleared fence")
	}
	if _, err = l.shards[1].engine.Get(ctx, []byte("saved")); err != ErrNotFound {
		t.Fatal("recovery resurrected blocked metadata", err)
	}
	if err = l.commitCheckedOperation(ctx, op, nil); err == nil {
		t.Fatal("missing protection accepted")
	}
}

type checkedCommitFault struct {
	Engine
	calls, failAt int
	after         func()
}

func (e *checkedCommitFault) Commit(ctx context.Context, rows []Mutation) error {
	e.calls++
	if e.calls == e.failAt {
		return errors.New("synthetic checked commit fault")
	}
	if err := e.Engine.Commit(ctx, rows); err != nil {
		return err
	}
	if e.after != nil {
		f := e.after
		e.after = nil
		f()
	}
	return nil
}
func TestCheckedOperationFaultAtEveryCommitBoundary(t *testing.T) {
	for _, boundary := range []string{"intent", "first-shard", "second-shard", "completion"} {
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			root := filepath.Join(t.TempDir(), "db")
			m, _ := NewManifest("pebble", strings.Repeat("7", 64), 2, 32<<20)
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			original := []Engine{l.shards[0].engine, l.shards[1].engine}
			fault := &checkedCommitFault{Engine: original[0], failAt: 1}
			shard := 0
			switch boundary {
			case "first-shard":
				fault.failAt = 2
			case "second-shard":
				shard = 1
				fault.Engine = original[1]
			case "completion":
				fault.failAt = 3
			}
			l.shards[shard].engine = fault
			op := checkedOperation{ID: "fault", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[0], Mutations: []Mutation{{Record: Record{[]byte("a"), []byte("one")}}}}, {Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("b"), []byte("two")}}}}}}
			if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err == nil {
				t.Fatal("fault missed")
			}
			if !l.fenced.Load() {
				t.Fatal("ambiguous commit did not fence")
			}
			l.shards[shard].engine = original[shard]
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err = l.recoverCheckedOperations(ctx, checkedPolicy(t)); err != nil {
				t.Fatal(err)
			}
			// A failed initial intent has no effects; normal redelivery completes it.
			if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
				t.Fatal(err)
			}
			for index, key := range []string{"a", "b"} {
				if _, err = l.shards[index].engine.Get(ctx, []byte(key)); err != nil {
					t.Fatal("missing durable effect", index, err)
				}
			}
		})
	}
}
func TestCheckedOperationFinishesAfterCancellationFollowingIntent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, _ := NewManifest("pebble", strings.Repeat("8", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.shards[0].engine = &checkedCommitFault{Engine: l.shards[0].engine, after: cancel}
	op := checkedOperation{ID: "cancel-after-intent", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{[]byte("committed"), []byte("yes")}}}}}}
	if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
		t.Fatal("durable intent stranded by cancellation", err)
	}
	if ctx.Err() == nil {
		t.Fatal("fixture failed to cancel")
	}
	if _, err = l.shards[1].engine.Get(context.Background(), []byte("committed")); err != nil {
		t.Fatal(err)
	}
}

type checkedBlockingCommit struct {
	Engine
	entered, release chan struct{}
}

func (e *checkedBlockingCommit) Commit(ctx context.Context, rows []Mutation) error {
	select {
	case e.entered <- struct{}{}:
	default:
	}
	<-e.release
	return e.Engine.Commit(ctx, rows)
}
func TestCheckedOperationSharedStructuralReadsDoNotSerializeFamilyWriters(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("9", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	reads := []checkedRead{}
	for _, owner := range m.Owners {
		r := checkedRead{Owner: owner, Key: []byte("trap/band/00/signature/"), Limit: 64}
		r.Digest, r.Missing, err = checkedReadDigest(ctx, l.shards[owner.Shard].engine, r)
		if err != nil {
			t.Fatal(err)
		}
		reads = append(reads, r)
	}
	blocking := &checkedBlockingCommit{Engine: l.shards[0].engine, entered: make(chan struct{}, 1), release: make(chan struct{})}
	l.shards[0].engine = blocking
	// No preparation is in progress; both operations retain the same read-only
	// structural ranges but mutate independent family owners.
	op := func(shard int) checkedOperation {
		return checkedOperation{ID: fmt.Sprint(shard), Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[shard], Reads: reads, Parts: []ShardOperation{{Owner: m.Owners[shard], Mutations: []Mutation{{Record: Record{[]byte(fmt.Sprintf("family/%d/head", shard)), []byte("fingerprints")}}}}}}
	}
	first := make(chan error, 1)
	policy := checkedPolicy(t)
	go func() { first <- l.commitCheckedOperation(ctx, op(0), policy) }()
	select {
	case <-blocking.entered:
	case <-time.After(3 * time.Second):
		close(blocking.release)
		<-first
		t.Fatal("first commit did not start")
	}
	second := make(chan error, 1)
	go func() { second <- l.commitCheckedOperation(ctx, op(1), policy) }()
	select {
	case err := <-second:
		close(blocking.release)
		if firstErr := <-first; firstErr != nil {
			t.Fatal(firstErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		close(blocking.release)
		<-first
		<-second
		t.Fatal("read-only structural ranges serialized independent writers")
	}
	l.operationMu.Lock()
	remaining := len(l.evidenceKeys)
	l.operationMu.Unlock()
	if remaining != 0 {
		t.Fatal("logical lock entries leaked", remaining)
	}
}

func (e *checkedCommitFault) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *checkedBlockingCommit) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
