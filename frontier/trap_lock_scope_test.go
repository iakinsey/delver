package frontier

import (
	"context"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/trap"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestTrapObservationKeepsAuthoritativeCommitLock(t *testing.T) {
	settings := trap.Default()
	settings.Automatic = false
	s, err := OpenStore(StoreParams{Path: t.TempDir(), Traps: &settings})
	require.NoError(t, err)
	defer s.Close()
	signature := make([]uint64, 64)
	for n := range signature {
		signature[n] = uint64(n + 1)
	}
	o := trap.Observation{URI: "http://source.test/page", Site: "source.test", Signature: signature, Tokens: 100, Links: settings.MinimumLinks + 1, Patterns: []uint64{1, 2, 3}, Targets: []uint64{1, 2, 3}, Destinations: []string{"destination.test"}}
	s.mu.Lock()
	done := make(chan error, 1)
	go func() { _, err := s.ObserveTrap(context.Background(), o); done <- err }()
	// Computation should proceed, but its synchronous commit still serializes
	// with the existing writer. Releasing the lock must not repeat analysis.
	select {
	case err := <-done:
		s.mu.Unlock()
		require.NoError(t, err)
		t.Fatal("trap commit bypassed the authoritative writer lock")
	case <-time.After(20 * time.Millisecond):
	}
	s.mu.Unlock()
	require.NoError(t, <-done)
}

func TestReadOnlyTrapObservationDoesNotBlockPublication(t *testing.T) {
	for _, state := range []string{"allow", "blocked", "sparse"} {
		t.Run(state, func(t *testing.T) {
			settings := trap.Default()
			s, err := OpenStore(StoreParams{Path: t.TempDir(), Traps: &settings})
			require.NoError(t, err)
			defer s.Close()
			signature := make([]uint64, 64)
			for n := range signature {
				signature[n] = uint64(n + 1)
			}
			o := trap.Observation{URI: "http://source.test/page", Site: "source.test", Signature: signature, Tokens: 100}
			if state != "sparse" {
				require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "trap/"+state+"/source.test", true) }))
			}
			version := s.db.MaxVersion()
			s.mu.Lock()
			type result struct {
				blocked bool
				err     error
			}
			done := make(chan result, 1)
			go func() { b, e := s.ObserveTrap(context.Background(), o); done <- result{b, e} }()
			select {
			case got := <-done:
				s.mu.Unlock()
				require.NoError(t, got.err)
				require.Equal(t, state == "blocked", got.blocked)
			case <-time.After(time.Second):
				s.mu.Unlock()
				<-done
				t.Fatal("read-only trap observation waited for publication writer")
			}
			require.Equal(t, version, s.db.MaxVersion(), "read-only observations must not commit")
		})
	}
}
