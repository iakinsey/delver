package frontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryConcurrentStandaloneDrainsPreserveProgress(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxPending: 8})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	requests := []message.FetcherRequest{{URI: "https://first.test/"}, {URI: "https://second.test/"}}
	require.NoError(t, s.StageDiscovery(ctx, "delivery", requests))

	// Hold the admission commit, after the first drain has obtained its pass.
	s.mu.Lock()
	held := true
	defer func() {
		if held {
			s.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, e := s.DrainDiscovery(ctx, 1); done <- e }()

	overlap := make(chan error, 1)
	go func() {
		n, e := s.DrainDiscovery(ctx, 8)
		if n < 1 {
			t.Errorf("standalone drain skipped eligible records: %d", n)
		}
		overlap <- e
	}()
	select {
	case e := <-overlap:
		t.Fatalf("standalone drain returned while another bounded pass was active: %v", e)
	case <-time.After(50 * time.Millisecond):
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.DrainDiscovery(canceled, 1)
	require.ErrorIs(t, err, context.Canceled)

	s.mu.Unlock()
	held = false
	require.NoError(t, <-done)
	require.NoError(t, <-overlap)
	n, err := s.DrainDiscovery(ctx, 8)
	require.NoError(t, err)
	require.Zero(t, n)
	// Acknowledged staging receipts still suppress replay after concurrent admission.
	require.NoError(t, s.StageDiscovery(ctx, "delivery", requests))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["admitted"])
	require.Zero(t, counts["deferred_discoveries"])
}
