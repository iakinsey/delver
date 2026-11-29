package frontier

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// Run independently with DELVER_CLEANUP_SCALE=1 go test ./frontier -run
// TestCleanupMillionStagedConcurrentAdmission -count=1 -timeout=30m -v.
func TestCleanupMillionStagedConcurrentAdmission(t *testing.T) {
	if os.Getenv("DELVER_CLEANUP_SCALE") != "1" {
		t.Skip("set DELVER_CLEANUP_SCALE=1 for the million-record cleanup workload")
	}
	root := t.TempDir()
	s, err := OpenStore(StoreParams{Path: filepath.Join(root, "db")})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	for batch := 0; batch < 1000; batch++ {
		requests := make([]message.FetcherRequest, 1000)
		for n := range requests {
			host := "allowed.test"
			if n%2 == 0 {
				host = "blocked.test"
			}
			requests[n].URI = fmt.Sprintf("http://%s/%d", host, batch*1000+n)
		}
		require.NoError(t, s.StageDiscovery(ctx, fmt.Sprint(batch), requests))
	}
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	s.SetProtection(p)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	var admitted atomic.Int64
	var scanning atomic.Bool
	writerCtx, stop := context.WithCancel(ctx)
	defer stop()
	writes := make(chan error, 1)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-writerCtx.Done():
				writes <- nil
				return
			case <-time.After(2 * time.Millisecond):
			}
			if e := s.Admit(writerCtx, message.FetcherRequest{URI: fmt.Sprintf("http://live.test/%d", n)}); e != nil {
				if writerCtx.Err() != nil {
					writes <- nil
				} else {
					writes <- e
				}
				return
			}
			if scanning.Load() {
				admitted.Add(1)
			}
		}
	}()
	var scanned int64
	progressCtx := protection.WithCleanupReporter(ctx, func(n int64) {
		scanned += n
		scanning.Store(true)
	})
	started := time.Now()
	require.NoError(t, s.PurgeMatching(progressCtx, match))
	countAtPurge := admitted.Load()
	require.Greater(t, countAtPurge, int64(10), "admission must progress during the actual million-record purge")
	require.NoError(t, s.VerifyNoMatches(progressCtx, match))
	require.Greater(t, admitted.Load(), countAtPurge, "admission must also progress during verification")
	stop()
	require.NoError(t, <-writes)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 500000, counts["deferred_discoveries"], "all unrelated staged URLs must survive")
	require.GreaterOrEqual(t, scanned, int64(1000000))
	t.Logf("cleanup_records_scanned=%d concurrent_admissions=%d elapsed=%s", scanned, admitted.Load(), time.Since(started))
}
