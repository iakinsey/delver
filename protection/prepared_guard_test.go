package protection

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestPreparedWriteGuardRechecksChangesAndOwnsItsReferences(t *testing.T) {
	p := policy(t)
	refs := []string{"https://late.test/"}
	guard := p.PrepareWriteGuard(refs)
	refs[0] = "https://unrelated.test/"
	calls := 0
	fn := func() error { calls++; return nil }
	for i := 0; i < 4; i++ {
		if err := guard(fn); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Trigger("https://late.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	if err := guard(fn); !errors.Is(err, ErrBlocked) || calls != 4 {
		t.Fatal("prepared stale/scope-mutated write admitted", calls, err)
	}
	if err := p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.writes) != 0 {
		t.Fatal("registered admission leaked between calls")
	}
}
func TestPreparedWriteGuardMatchesDirectGuard(t *testing.T) {
	p := policy(t)
	if _, err := p.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	for _, refs := range [][]string{nil, {""}, {"https://allowed.test/"}, {"https://blocked.test/"}, {"https://a.blocked.test/path"}, {"https://user:pass@blocked.test/"}, {"HTTPS://BLOCKED.TEST/path"}, {"bad input"}, {"http://[2001:db8::1]/"}, {"https://bücher.test/"}, {"https://allowed.test/", "https://blocked.test/"}} {
		directCalled, preparedCalled := false, false
		direct := p.GuardMany(refs, func() error { directCalled = true; return nil })
		prepared := p.PrepareWriteGuard(refs)
		for i := 0; i < 3; i++ {
			err := prepared(func() error { preparedCalled = true; return nil })
			if (direct == nil) != (err == nil) || errors.Is(direct, ErrBlocked) != errors.Is(err, ErrBlocked) || directCalled != preparedCalled {
				t.Fatal("matching semantics differ", refs, direct, err)
			}
		}
	}
}
func TestConcurrentPreparedWriteGuardsRemainVisibleToCleanup(t *testing.T) {
	p := policy(t)
	guard := p.PrepareWriteGuard([]string{"https://allowed.test/"})
	const n = 24
	var entered sync.WaitGroup
	entered.Add(n)
	release := make(chan struct{})
	done := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() { done <- guard(func() error { entered.Done(); <-release; return nil }) }()
	}
	entered.Wait()
	p.mu.RLock()
	active := len(p.writes)
	p.mu.RUnlock()
	if active != n {
		t.Fatal("concurrent write ownership lost", active)
	}
	if _, err := p.Trigger("https://allowed.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.WaitWrites(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cleanup passed active prepared writes", err)
	}
	close(release)
	for i := 0; i < n; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if err := guard(func() error { t.Error("blocked new write ran"); return nil }); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	if err := p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestPreparedWriteGuardReleasesAfterCallbackPanic(t *testing.T) {
	p := policy(t)
	guard := p.PrepareWriteGuard([]string{"https://allowed.test/"})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("missing synthetic panic")
			}
		}()
		_ = guard(func() error { panic("synthetic") })
	}()
	if err := p.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
}
