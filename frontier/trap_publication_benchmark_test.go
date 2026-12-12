package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

// Models publication competing with a retained, cross-site structural family.
// Payloads are synthetic; both paths keep synchronous commits and all observations.
func BenchmarkPublicationWithTrapAnalysis(b *testing.B) {
	settings := trap.Default()
	settings.Automatic = false
	s, err := OpenStore(StoreParams{Path: b.TempDir(), Traps: &settings, MaxPending: 4096, MaxPendingPerOrigin: 4096})
	require.NoError(b, err)
	defer s.Close()
	policy, err := protection.Open(filepath.Join(b.TempDir(), "policy.sqlite"))
	require.NoError(b, err)
	defer policy.Close()
	s.SetProtection(policy)
	ctx := context.Background()
	signature := make([]uint64, 64)
	for n := range signature {
		signature[n] = uint64(n + 1)
	}
	observation := trap.Observation{URI: "http://member-0.test/page", Site: "member-0.test", Signature: signature, Tokens: 100, Links: 20, Patterns: []uint64{1, 2, 3}, Targets: []uint64{1, 2, 3}, Destinations: []string{"destination.test"}}
	_, err = s.ObserveTrap(ctx, observation)
	require.NoError(b, err)
	require.NoError(b, s.update(func(tx *badger.Txn) error {
		candidates, e := structureCandidates(tx, "trap/band/", signature)
		if e != nil {
			return e
		}
		family, _, e := closestTrapFamily(tx, candidates, signature, settings.Similarity)
		if e != nil {
			return e
		}
		for n := 0; n < 80; n++ {
			member := fmt.Sprintf("member-%d.test", n)
			patterns := make([]uint64, 4096)
			for p := range patterns {
				patterns[p] = uint64(p + 1)
			}
			family.SitePatterns[member] = patterns
			family.Observations = append(family.Observations, TrapMeasurement{Site: member, URI: "http://" + member + "/page", Links: 20})
		}
		return write(tx, "trap/family/"+family.ID, family)
	}))
	requests := make([]message.FetcherRequest, 128)
	for n := range requests {
		requests[n] = message.FetcherRequest{URI: fmt.Sprintf("http://ready.test/%d", n)}
	}
	require.NoError(b, s.StageDiscovery(ctx, "initial", requests))
	_, err = s.DrainDiscovery(ctx, 128)
	require.NoError(b, err)
	stop := make(chan struct{})
	type observationResult struct {
		count int
		err   error
	}
	done := make(chan observationResult, 1)
	go func() {
		count := 0
		for {
			select {
			case <-stop:
				done <- observationResult{count: count}
				return
			default:
			}
			o := observation
			o.Site = fmt.Sprintf("member-%d.test", count%80)
			o.URI = "http://" + o.Site + "/page"
			if _, e := s.ObserveTrap(ctx, o); e != nil {
				done <- observationResult{count: count, err: e}
				return
			}
			count++
		}
	}()
	b.ReportAllocs()
	b.ResetTimer()
	started := time.Now()
	for n := 0; n < b.N; n++ {
		require.NoError(b, s.StageDiscovery(ctx, fmt.Sprintf("replay-%d", n), requests))
		_, err = s.DrainDiscovery(ctx, 128)
		require.NoError(b, err)
	}
	b.StopTimer()
	elapsed := time.Since(started)
	close(stop)
	result := <-done
	require.NoError(b, result.err)
	b.ReportMetric(float64(result.count)/elapsed.Seconds(), "observations/s")
}
