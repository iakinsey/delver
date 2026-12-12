package frontier

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkDiscoveryAdmissionCommit(b *testing.B) { benchmarkDiscoveryCommit(b, true) }
func BenchmarkDiscoveryReplayCommit(b *testing.B)    { benchmarkDiscoveryCommit(b, false) }
func benchmarkDiscoveryCommit(b *testing.B, fresh bool) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: b.TempDir(), MaxPending: 1000000})
	require.NoError(b, err)
	defer s.Close()
	policy, err := protection.Open(filepath.Join(b.TempDir(), "policy.sqlite"))
	require.NoError(b, err)
	defer policy.Close()
	s.SetProtection(policy)
	requests := admissionRequests(128, "")
	require.NoError(b, s.StageDiscovery(ctx, "initial", requests))
	_, err = s.DrainDiscovery(ctx, 128)
	require.NoError(b, err)
	commits := uint64(0)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		if fresh {
			requests = admissionRequests(128, "")
			for i := range requests {
				requests[i].URI += fmt.Sprintf("/%d", n)
			}
		}
		require.NoError(b, s.StageDiscovery(ctx, fmt.Sprintf("batch-%d", n), requests))
		before := s.db.MaxVersion()
		b.StartTimer()
		count, err := s.DrainDiscovery(ctx, 128)
		b.StopTimer()
		require.NoError(b, err)
		require.Equal(b, 128, count)
		commits += s.db.MaxVersion() - before
		b.StartTimer()
	}
	b.StopTimer()
	b.ReportMetric(float64(commits)/float64(b.N), "commits/batch")
}

// A mixed window must advance ready hosts without discarding its saturated host.
func BenchmarkMixedStagingAdmission(b *testing.B) {
	ctx := context.Background()
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: b.TempDir(), MaxPending: 1000000, MaxPendingPerOrigin: 1, RepeatedPages: &settings})
	require.NoError(b, err)
	defer s.Close()
	policy, err := protection.Open(filepath.Join(b.TempDir(), "policy.sqlite"))
	require.NoError(b, err)
	defer policy.Close()
	s.SetProtection(policy)
	require.NoError(b, s.Admit(ctx, message.FetcherRequest{URI: "http://busy.test/active"}))
	for batch := 0; batch < b.N; batch++ {
		requests := make([]message.FetcherRequest, 128)
		for n := range requests {
			serial := batch*128 + n
			uri := fmt.Sprintf("http://ready-%d.test/page", serial)
			if n%2 == 0 {
				uri = fmt.Sprintf("http://busy.test/%d", serial)
			}
			requests[n] = message.FetcherRequest{URI: uri, Origin: "http://source.test/", ScopeRoot: "http://source.test/"}
		}
		require.NoError(b, s.StageDiscovery(ctx, fmt.Sprintf("mixed-%d", batch), requests))
	}
	commits := s.db.MaxVersion()
	b.ReportAllocs()
	b.ResetTimer()
	started := time.Now()
	for n := 0; n < b.N; n++ {
		_, err = s.DrainDiscovery(ctx, 128)
		require.NoError(b, err)
	}
	b.StopTimer()
	elapsed := time.Since(started)
	committed := s.db.MaxVersion() - commits
	counts, err := s.Counts()
	require.NoError(b, err)
	admitted := counts["admitted"] - 1
	b.ReportMetric(float64(admitted)/elapsed.Seconds(), "admitted/s")
	b.ReportMetric(float64(committed)/float64(b.N), "commits/pass")
	// Verify every eligible record remains reachable after the measured prefix.
	for n := 0; counts["admitted"] < int64(1+b.N*64) && n < b.N*4+16; n++ {
		_, err = s.DrainDiscovery(ctx, 128)
		require.NoError(b, err)
		counts, err = s.Counts()
		require.NoError(b, err)
	}
	require.EqualValues(b, 1+b.N*64, counts["admitted"])
	require.EqualValues(b, b.N*64, counts["deferred_discoveries"])
}
