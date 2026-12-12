package cleanupcandidate

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHistoryCleanupSharesOnePassAndRetriesFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	ctx := WithHistoryCleanup(context.Background())
	failure := errors.New("controlled cleanup failure")
	if err := CleanHistoryOnce(ctx, path, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := CleanHistoryOnce(ctx, path, func() error { calls.Add(1); return nil }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("shared history was rescanned", calls.Load())
	}
	for _, next := range []context.Context{WithHistoryCleanup(context.Background()), context.Background()} {
		if err := CleanHistoryOnce(next, path, func() error { calls.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 3 {
		t.Fatal("new operations inherited old cleanup success")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := CleanHistoryOnce(cancelled, path, func() error { t.Fatal("cancelled cleanup ran"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestHistoryCleanupCancelledWaiterDoesNotCancelOwner(t *testing.T) {
	ctx := WithHistoryCleanup(context.Background())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	go func() { done <- CleanHistoryOnce(ctx, path, func() error { close(entered); <-release; return nil }) }()
	<-entered
	waiter, cancel := context.WithCancel(ctx)
	cancel()
	if err := CleanHistoryOnce(waiter, path, func() error { t.Fatal("duplicate cleanup ran"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := CleanHistoryOnce(ctx, path, func() error { t.Fatal("successful owner was not shared"); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryCleanupPanicDoesNotMemoizeSuccess(t *testing.T) {
	ctx := WithHistoryCleanup(context.Background())
	path := filepath.Join(t.TempDir(), "history.jsonl")
	func() {
		defer func() {
			if recover() == nil {
				t.Error("cleanup panic was swallowed")
			}
		}()
		CleanHistoryOnce(ctx, path, func() error { panic("controlled failure") })
	}()
	called := false
	if err := CleanHistoryOnce(ctx, path, func() error { called = true; return nil }); err != nil || !called {
		t.Fatal(called, err)
	}
}
