package frontier

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// Keep the controlled lock diagnosis runnable for retained and rejected designs.
func TestStagedCleanupContentionDiagnosis(t *testing.T) {
	if os.Getenv("DELVER_CLEANUP_CONTENTION_DIAG") != "1" {
		t.Skip("set DELVER_CLEANUP_CONTENTION_DIAG=1 for controlled lock diagnosis")
	}
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db")})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: "https://staged.test/page"}}))
	entered, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	cleanup := make(chan error, 1)
	go func() {
		cleanup <- s.PurgeMatching(ctx, func(uri string) bool {
			if strings.Contains(uri, "staged.test") {
				once.Do(func() { close(entered) })
				<-release
			}
			return false
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not reach the staged predicate")
	}
	admitted := make(chan error, 1)
	started := time.Now()
	go func() { admitted <- s.Admit(ctx, message.FetcherRequest{URI: "https://unrelated.test/page"}) }()
	blocked := false
	select {
	case err = <-admitted:
		require.NoError(t, err)
	case <-time.After(200 * time.Millisecond):
		blocked = true
	}
	t.Logf("unrelated_admission_blocked=%v observed_wait=%s", blocked, time.Since(started))
	unblock()
	if blocked {
		require.NoError(t, <-admitted)
	}
	require.NoError(t, <-cleanup)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["admitted"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
}
