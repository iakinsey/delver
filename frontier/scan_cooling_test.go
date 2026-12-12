package frontier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestCoolingFastPathKeepsReadySiblingOrigins(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
			t.Run(fmt.Sprintf("%v/%s", repeated, strategy), func(t *testing.T) {
				p := StoreParams{Path: t.TempDir(), MaxPending: 2000, MaxPendingPerOrigin: 2000}
				if repeated {
					r := repetition.Default()
					p.RepeatedPages = &r
				}
				s, err := OpenStore(p)
				require.NoError(t, err)
				defer s.Close()
				ctx := context.Background()
				for i := 0; i < 300; i++ {
					require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://busy.example.com/path/%d", i), Depth: i % 3}))
				}
				ready := "http://ready.example.com/"
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: ready}))
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					return write(tx, "cool/busy.example.com", time.Now().Add(time.Hour).UnixNano())
				}))
				page, err := s.ScanCandidates(ctx, strategy, ScanCursor{}, 1000)
				require.NoError(t, err)
				require.Len(t, page.Candidates, 1)
				require.Equal(t, ready, page.Candidates[0].Request.URI)
				wantCooling := 300
				if strategy == "host_diverse" || strategy == "adaptive" {
					wantCooling = 100
				}
				require.Equal(t, wantCooling, page.Cooling)
				// Expiry changes eligibility on the next sweep; no stale readiness cache.
				require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "cool/busy.example.com", int64(0)) }))
				next, err := s.ScanCandidates(ctx, strategy, ScanCursor{}, 1000)
				require.NoError(t, err)
				require.NotEmpty(t, next.Candidates)
				found := false
				for _, c := range next.Candidates {
					if c.Request.Host == "busy.example.com" {
						found = true
					}
				}
				require.True(t, found)
			})
		}
	}
}

func TestPhysicalPriorityLookaheadDoesNotStickToCoolingClass(t *testing.T) {
	for _, repeatedCold := range []bool{false, true} {
		for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
			t.Run(fmt.Sprintf("repeatedCold=%v/%s", repeatedCold, strategy), func(t *testing.T) {
				s := repeatedTestStore(t, repetition.Default())
				confirmRepeatedFixture(t, s)
				maintainRepeated(t, s)
				ctx := context.Background()
				coldOrigin, readyOrigin := "", "http://mirror-0.test/"
				if repeatedCold {
					coldOrigin, readyOrigin = readyOrigin, coldOrigin
					s.repeatedScanStep.Store(99)
				}
				for i := 0; i < 1000; i++ {
					require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://cool-%04d.test/", i), Origin: coldOrigin}))
				}
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://ready.test/", Origin: readyOrigin}))
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					for i := 0; i < 1000; i++ {
						if err := write(tx, fmt.Sprintf("cool/cool-%04d.test", i), time.Now().Add(time.Hour).UnixNano()); err != nil {
							return err
						}
					}
					return nil
				}))
				before, err := s.RepeatedDispatchStep()
				require.NoError(t, err)
				page, err := s.ScanCandidates(ctx, strategy, ScanCursor{}, 64)
				require.NoError(t, err)
				require.LessOrEqual(t, page.Inspected, 64)
				require.Len(t, page.Candidates, 1)
				require.Equal(t, "http://ready.test/", page.Candidates[0].Request.URI)
				after, err := s.RepeatedDispatchStep()
				require.NoError(t, err)
				require.Equal(t, before, after, "lookahead consumed a durable publication turn")
			})
		}
	}
}
