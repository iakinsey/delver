package report

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestConcurrentReportReadsReuseConnections(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	require.NoError(t, s.Response(ctx, "http://fixture.test/", 200))
	start := make(chan struct{})
	done := make(chan error, 8)
	for n := 0; n < 8; n++ {
		go func(n int) {
			<-start
			for i := 0; i < 16; i++ {
				if n%2 == 0 {
					_, err := s.Counts(ctx)
					if err != nil {
						done <- err
						return
					}
				}
				if n%2 == 1 {
					if err := s.Response(ctx, fmt.Sprintf("http://fixture.test/%d/%d", n, i), 200); err != nil {
						done <- err
						return
					}
				}
			}
			done <- nil
		}(n)
	}
	close(start)
	for n := 0; n < 8; n++ {
		require.NoError(t, <-done)
	}
	stats := s.Performance()
	t.Log(stats)
	require.Zero(t, stats["connections_closed_idle"], "concurrent readers must not reopen SQLite connections per delivery")
}
