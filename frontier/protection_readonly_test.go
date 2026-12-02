package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestPurgeUnmatchedChunksDoNotWaitForUnrelatedWriter(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			p := StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxPending: 512}
			if repeated {
				settings := repetition.Default()
				p.RepeatedPages = &settings
			}
			s, err := OpenStore(p)
			require.NoError(t, err)
			defer s.Close()
			if repeated {
				require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
					for i := 0; i < 256; i++ {
						if e := write(tx, fmt.Sprintf("repeated/page/%04d", i), map[string]string{"uri": fmt.Sprintf("https://safe.test/%d", i)}); e != nil {
							return e
						}
					}
					return nil
				}))
			} else {
				requests := make([]message.FetcherRequest, 256)
				for i := range requests {
					requests[i].URI = fmt.Sprintf("https://safe.test/%04d", i)
				}
				require.NoError(t, s.StageDiscovery(context.Background(), "safe", requests))
				_, err = s.DrainDiscovery(context.Background(), 256)
				require.NoError(t, err)
			}
			progressed := make(chan struct{})
			var once sync.Once
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = protection.WithCleanupReporter(ctx, func(n int64) {
				if n >= 128 {
					once.Do(func() { close(progressed) })
				}
			})
			done := make(chan error, 1)
			s.mu.Lock()
			go func() { done <- s.PurgeMatching(ctx, func(string) bool { return false }) }()
			advanced := false
			select {
			case <-progressed:
				advanced = true
			case <-time.After(time.Second):
			}
			s.mu.Unlock()
			select {
			case err = <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("cleanup did not finish after writer released")
			}
			require.True(t, advanced, "nonmatching chunks must scan while an unrelated writer owns the frontier mutex")
		})
	}
}

func TestPurgeWriteFallbackRechecksCurrentReferences(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db")})
	require.NoError(t, err)
	defer s.Close()
	uri, restricted := "https://safe.test/page", "https://restricted.test/"
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: uri, Origin: restricted, ScopeRoot: "https://old-root.test/"}))
	observed := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	match := func(raw string) bool {
		if raw == restricted {
			once.Do(func() { close(observed) })
			return true
		}
		return false
	}
	done := make(chan error, 1)
	s.mu.Lock()
	go func() { done <- s.PurgeMatching(ctx, match) }()
	inspected := false
	select {
	case <-observed:
		inspected = true
	case <-time.After(time.Second):
	}
	updateErr := s.db.Update(func(tx *badger.Txn) error {
		var c Candidate
		if e := read(tx, "u/"+uri, &c); e != nil {
			return e
		}
		c.Request.Origin = "https://new-parent.test/"
		c.Request.ScopeRoot = "https://new-root.test/"
		return write(tx, "u/"+uri, c)
	})
	s.mu.Unlock()
	require.NoError(t, updateErr)
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("write fallback did not finish")
	}
	require.True(t, inspected, "matching chunk must be inspected before waiting for its write lock")
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var c Candidate
		if e := read(tx, "u/"+uri, &c); e != nil {
			return e
		}
		require.Equal(t, "https://new-parent.test/", c.Request.Origin)
		require.Equal(t, "https://new-root.test/", c.Request.ScopeRoot)
		require.False(t, c.NormalPinned, "stale speculative contents must not overwrite the current record")
		return nil
	}))
}
