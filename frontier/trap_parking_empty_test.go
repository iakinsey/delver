package frontier

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParkTrapsEmptyDoesNotWaitForWriter(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- s.ParkTraps(context.Background(), nil) }()
	select {
	case err := <-done:
		s.mu.Unlock()
		require.NoError(t, err)
	case <-time.After(time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("empty parking waited for an unrelated writer")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, s.ParkTraps(ctx, nil), context.Canceled)
}
