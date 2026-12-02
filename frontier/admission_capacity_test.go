package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryPartialCapacityStateAndCommits(t *testing.T) {
	for _, available := range []int{1, 2, 7, 31, 64, 127} {
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxPending: 128})
			require.NoError(t, err)
			defer s.Close()
			initial := make([]message.FetcherRequest, 128-available)
			for i := range initial {
				initial[i].URI = fmt.Sprintf("https://initial.test/%d", i)
			}
			require.NoError(t, s.StageDiscovery(ctx, "initial", initial))
			_, err = s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			backlog := make([]message.FetcherRequest, 256)
			for i := range backlog {
				backlog[i].URI = fmt.Sprintf("https://backlog.test/%d", i)
			}
			require.NoError(t, s.StageDiscovery(ctx, "backlog", backlog))
			before := admissionVersion(s)
			n, err := s.DrainDiscovery(ctx, 256)
			require.NoError(t, err)
			commits := admissionVersion(s) - before
			t.Logf("available=%d consumed=%d commits=%d", available, n, commits)
			require.LessOrEqual(t, commits, uint64(2), "partial headroom must use one admission commit and one receipt commit")
			require.Equal(t, available, n)
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 128, counts["pending_and_active"])
			require.EqualValues(t, 256-available, counts["deferred_discoveries"])
			require.NoError(t, s.StageDiscovery(ctx, "backlog", backlog))
			afterReplay, err := s.Counts()
			require.NoError(t, err)
			require.Equal(t, counts, afterReplay)
		})
	}
}

func TestDiscoveryPartialCapacityKeepsEntriesBeyondKnownPrefix(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxPending: 8}
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	initial := make([]message.FetcherRequest, 6)
	for i := range initial {
		initial[i] = message.FetcherRequest{URI: fmt.Sprintf("https://known.test/%d", i), Depth: 2, Hops: 1}
	}
	require.NoError(t, s.StageDiscovery(ctx, "initial", initial))
	_, err = s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	backlog := append([]message.FetcherRequest{}, initial[:4]...)
	for i := range backlog {
		backlog[i].Depth, backlog[i].Hops = 1, 0
		backlog[i].Origin = "https://parent.test/source"
	}
	for i := 0; i < 32; i++ {
		backlog = append(backlog, message.FetcherRequest{URI: fmt.Sprintf("https://new.test/%d", i)})
	}
	require.NoError(t, s.StageDiscovery(ctx, "backlog", backlog))
	n, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	rows, _, err := s.Pending(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 8)
	for _, row := range rows {
		for _, improved := range backlog[:4] {
			if row.Request.URI == improved.URI {
				require.Equal(t, improved.Depth, row.Request.Depth)
				require.Equal(t, improved.Hops, row.Request.Hops)
			}
		}
	}
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	seen := map[string]bool{}
	for pass := 0; pass < 10; pass++ {
		rows, _, err = s.Pending(ctx, "", 128)
		require.NoError(t, err)
		for _, row := range rows {
			require.False(t, seen[row.Request.URI], row.Request.URI)
			seen[row.Request.URI] = true
			require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: row.Request, Success: true, HTTPCode: 200}))
		}
		_, err = s.DrainDiscovery(ctx, 128)
		require.NoError(t, err)
		counts, e := s.Counts()
		require.NoError(t, e)
		if counts["pending_and_active"] == 0 && counts["deferred_discoveries"] == 0 {
			break
		}
	}
	require.Len(t, seen, 38)
	require.NoError(t, s.StageDiscovery(ctx, "backlog", backlog))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 38, counts["admitted"])
	require.Zero(t, counts["pending_and_active"])
	require.Zero(t, counts["deferred_discoveries"])
}

func TestDiscoveryPartialCapacityDoesNotFragmentKnownWindow(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxPending: 129})
	require.NoError(t, err)
	defer s.Close()
	requests := make([]message.FetcherRequest, 128)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("https://known.test/%d", i), Depth: 2}
	}
	require.NoError(t, s.StageDiscovery(ctx, "initial", requests))
	_, err = s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	for i := range requests {
		requests[i].Depth = 1
	}
	require.NoError(t, s.StageDiscovery(ctx, "better", requests))
	before := admissionVersion(s)
	n, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 128, n)
	require.LessOrEqual(t, admissionVersion(s)-before, uint64(2), "known paths do not consume free slots or require scalar commits")
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 128, counts["pending_and_active"])
	require.Zero(t, counts["deferred_discoveries"])
}
