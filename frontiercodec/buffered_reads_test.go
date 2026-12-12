package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

type countedOwnedReads struct {
	Engine
	calls map[string]int
}

func (e *countedOwnedReads) Get(ctx context.Context, key []byte) ([]byte, error) {
	e.calls[string(key)]++
	return e.Engine.Get(ctx, key)
}

func TestOwnedURLReadMemoizationIsLocalBoundedAndReadYourWrites(t *testing.T) {
	ctx := context.Background()
	raw, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	e := &countedOwnedReads{Engine: raw, calls: map[string]int{}}
	if err = e.Commit(ctx, []Mutation{{Record: Record{[]byte("url/known"), []byte("original")}}, {Record: Record{[]byte("trap/blocked/site"), []byte("old")}}}); err != nil {
		t.Fatal(err)
	}
	plain := newBufferedEngine(e)
	for i := 0; i < 2; i++ {
		if _, err = plain.Get(ctx, []byte("url/known")); err != nil {
			t.Fatal(err)
		}
	}
	if e.calls["url/known"] != 2 || plain.readCache != nil {
		t.Fatal("unowned reader was cached")
	}
	b := newBufferedEngine(urlMutationEngine{Engine: e, memoize: true})
	child := newBufferedEngine(b)
	v, err := child.Get(ctx, []byte("url/known"))
	if err != nil {
		t.Fatal(err)
	}
	v[0] = 'X'
	v, err = child.Get(ctx, []byte("url/known"))
	if err != nil || string(v) != "original" {
		t.Fatal("caller mutated cached bytes", string(v), err)
	}
	if e.calls["url/known"] != 3 {
		t.Fatal("duplicate read reached storage", e.calls)
	}
	for i := 0; i < 2; i++ {
		if _, err = child.Get(ctx, []byte("state/missing")); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if e.calls["state/missing"] != 1 {
		t.Fatal("negative read not memoized")
	}
	if err = child.Commit(ctx, []Mutation{{Record: Record{[]byte("url/known"), []byte("new")}}, {Record: Record{[]byte("state/missing"), []byte("created")}}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := child.readCache["url/known"]; ok {
		t.Fatal("superseded cached bytes retained")
	}
	if err = child.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err = b.Get(ctx, []byte("url/known")); err != nil || string(v) != "new" {
		t.Fatal("parent missed child write", string(v), err)
	}
	if v, err = b.Get(ctx, []byte("state/missing")); err != nil || string(v) != "created" {
		t.Fatal("negative cache hid write", string(v), err)
	}
	if _, err = b.Get(ctx, []byte("trap/blocked/site")); err != nil {
		t.Fatal(err)
	}
	if err = e.Commit(ctx, []Mutation{{Record: Record{[]byte("trap/blocked/site"), []byte("changed")}}}); err != nil {
		t.Fatal(err)
	}
	if v, err = b.Get(ctx, []byte("trap/blocked/site")); err != nil || string(v) != "changed" {
		t.Fatal("concurrent metadata was cached", string(v), err)
	}
	if err = b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	fresh := newBufferedEngine(urlMutationEngine{Engine: e, memoize: true})
	if v, err = fresh.Get(ctx, []byte("url/known")); err != nil || string(v) != "new" {
		t.Fatal("committed state lost", string(v), err)
	}
	if e.calls["url/known"] != 4 {
		t.Fatal("cache escaped transaction ownership")
	}
	if err = e.Commit(ctx, []Mutation{{Record: Record{[]byte("state/large"), []byte(strings.Repeat("x", bufferedReadBytes))}}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = fresh.Get(ctx, []byte("state/large")); err != nil {
			t.Fatal(err)
		}
	}
	if e.calls["state/large"] != 2 {
		t.Fatal("oversized value cached")
	}
	for i := 0; i < 200; i++ {
		if _, err = fresh.Get(ctx, []byte(fmt.Sprintf("state/absent-%d", i))); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if fresh.readBytes > bufferedReadBytes || len(fresh.readCache) > bufferedReadEntries {
		t.Fatal("read cache exceeded bound")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = fresh.Get(cancelled, []byte("url/known")); !errors.Is(err, context.Canceled) {
		t.Fatal("cached read ignored cancellation", err)
	}
}
