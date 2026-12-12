package protection

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestGuardManyDuplicateReferencesPreserveChecksAndFence(t *testing.T) {
	p := policy(t)
	refs := make([]string, 768)
	for i := range refs {
		refs[i] = "http://allowed.test/"
	}
	calls := 0
	if err := p.GuardMany(refs, func() error { calls++; return nil }); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	_, err := p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	// Exceed the cache bound and put a blocked destination after it. No unseen
	// destination may be omitted merely because deduplication is full.
	for i := 0; i < 2048; i++ {
		refs = append(refs, fmt.Sprintf("http://allowed.test/%d", i))
	}
	refs = append(refs, "http://blocked.test/")
	if err = p.GuardMany(refs, func() error { t.Error("blocked callback ran"); return nil }); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	refs = refs[:768]
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() { done <- p.GuardMany(refs, func() error { close(entered); <-release; return nil }) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	err = p.WaitWrites(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("write fence passed an active duplicate guard", err)
	}
	close(release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An earlier allowed call never caches a decision across policy changes.
	_, err = p.Trigger("http://allowed.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	if err = p.GuardMany(refs, func() error { t.Error("stale allowed decision"); return nil }); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
}

func BenchmarkGuardManyStagedReferences(b *testing.B) {
	p, err := Open(filepath.Join(b.TempDir(), "policy.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	defer p.Close()
	refs := make([]string, 0, 768)
	for i := 0; i < 128; i++ {
		uri := fmt.Sprintf("http://destination-%03d.fixture.test/path", i)
		refs = append(refs, uri, "http://source.fixture.test/", "http://scope.fixture.test/", uri, "http://source.fixture.test/", "http://scope.fixture.test/")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = p.GuardMany(refs, func() error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}
