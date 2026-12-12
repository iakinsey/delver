package protection

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestGuardRejectsSnapshotChangedBeforeWriteRegistration(t *testing.T) {
	p := policy(t)
	before := p.current.Load()
	if _, err := p.Trigger("https://late.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	for _, blocked := range []bool{false, true} {
		if _, err := p.registerWrite(before, blocked); !errors.Is(err, ErrChanged) {
			t.Fatal("stale decision registered", err)
		}
	}
	if err := p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.Guard("https://late.test/", func() error { t.Error("late block bypassed"); return nil }); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
}

func TestConcurrentGuardsRemainVisibleToCleanup(t *testing.T) {
	p := policy(t)
	const count = 32
	var entered sync.WaitGroup
	entered.Add(count)
	release := make(chan struct{})
	done := make(chan error, count)
	for i := 0; i < count; i++ {
		go func() {
			done <- p.Guard("https://allowed.test/", func() error { entered.Done(); <-release; return nil })
		}()
	}
	entered.Wait()
	p.mu.RLock()
	n := len(p.writes)
	p.mu.RUnlock()
	if n != count {
		t.Fatal("guard ownership lost", n)
	}
	_, err := p.Trigger("https://allowed.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err = p.WaitWrites(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cleanup passed active guards", err)
	}
	close(release)
	for i := 0; i < count; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if err = p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
}
