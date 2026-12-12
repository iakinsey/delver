package cleanupcandidate

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
)

// Rejected runtime candidate retained for reproducible, test-only comparisons.
// Path-only coalescing cannot safely cover custom participants with different
// storage predicates. The application does not import this package.
type historyCleanupKey struct{}
type historyCleanupResult struct {
	done chan struct{}
	err  error
}
type historyCleanupPass struct {
	mu    sync.Mutex
	files map[string]*historyCleanupResult
}

// WithHistoryCleanup scopes one fenced purge predicate across its managed
// history destinations. Multiple writers may own the same path. Each writer
// must still refresh its handle, and final verification is never memoized.
// A resumed operation starts a new scope and inspects every destination again.
func WithHistoryCleanup(ctx context.Context) context.Context {
	return context.WithValue(ctx, historyCleanupKey{}, &historyCleanupPass{files: map[string]*historyCleanupResult{}})
}

// CleanHistoryOnce shares only a successful physical cleanup of this path.
// The caller must keep excluded writes fenced for the scope's lifetime.
// Hard links remain distinct paths: atomically replacing one does not clean
// the other. Errors are retryable and cancellation never reports completion.
func CleanHistoryOnce(ctx context.Context, path string, clean func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pass, ok := ctx.Value(historyCleanupKey{}).(*historyCleanupPass)
	if !ok {
		return clean()
	}
	key, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if absolute, err := filepath.Abs(resolved); err == nil {
			key = absolute
		}
	}
	pass.mu.Lock()
	if existing := pass.files[key]; existing != nil {
		pass.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-existing.done:
			if err := ctx.Err(); err != nil {
				return err
			}
			return existing.err
		}
	}
	result := &historyCleanupResult{done: make(chan struct{})}
	pass.files[key] = result
	pass.mu.Unlock()
	finished := false
	defer func() {
		if !finished {
			pass.mu.Lock()
			result.err = errors.New("history cleanup interrupted")
			delete(pass.files, key)
			close(result.done)
			pass.mu.Unlock()
		}
	}()
	err = clean()
	if err == nil {
		err = ctx.Err()
	}
	pass.mu.Lock()
	result.err = err
	if err != nil {
		delete(pass.files, key)
	}
	close(result.done)
	finished = true
	pass.mu.Unlock()
	return err
}
