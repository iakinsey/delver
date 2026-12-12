package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestCompletedBetterPathsRespectBatchHeadroom(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 4096, OriginDelay: Lifetime(time.Nanosecond)})
			require.NoError(t, err)
			defer s.Close()
			requests := []message.FetcherRequest{}
			for n := 0; n < 128; n++ {
				uri := fmt.Sprintf("http://same.test/%03d", n)
				c := reserveURL(t, s, uri)
				require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
				// Keep the retained terminal path strictly worse than the new discovery.
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					var c Candidate
					if err := read(tx, "u/"+uri, &c); err != nil {
						return err
					}
					c.Request.Depth = 5
					return write(tx, "u/"+uri, c)
				}))
				requests = append(requests, message.FetcherRequest{URI: uri, Depth: 1})
			}
			s.params.MaxPendingPerOrigin = 1
			require.NoError(t, s.StageDiscovery(ctx, "completed-better-paths", requests))
			controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
			require.NoError(t, err)
			defer controller.Close()
			s.SetFlow(controller)
			before := s.db.MaxVersion()
			var count int
			if legacy {
				count, err = s.legacyDrainDiscoveryBench(ctx, 128)
			} else {
				count, err = s.DrainDiscovery(ctx, 128)
			}
			require.NoError(t, err)
			require.Equal(t, 1, count)
			commits := s.db.MaxVersion() - before
			t.Logf("commits=%d", commits)
			operations := controller.Snapshot().Counters["storage_operations"]
			t.Logf("frontier operations=%d", operations)
			require.LessOrEqual(t, commits, uint64(3))
			if legacy {
				require.GreaterOrEqual(t, operations, int64(128))
			} else {
				require.LessOrEqual(t, operations, int64(5))
			}
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 1, counts["pending_and_active"])
			require.EqualValues(t, 127, counts["deferred_discoveries"])
			if !legacy {
				pending, _, err := s.Pending(ctx, "", 128)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				c, err := s.Reserve(ctx, pending[0])
				require.NoError(t, err)
				require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
				count, err = s.DrainDiscovery(ctx, 128)
				require.NoError(t, err)
				require.Equal(t, 1, count)
			}
		})
	}
}
func TestTerminalNoopDoesNotHideLaterReopenCapacity(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 1})
	require.NoError(t, err)
	defer s.Close()
	c := reserveURL(t, s, "http://same.test/a")
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		var c Candidate
		if err := read(tx, "u/http://same.test/a", &c); err != nil {
			return err
		}
		c.Request.Depth = 3
		return write(tx, "u/http://same.test/a", c)
	}))
	requests := []message.FetcherRequest{{URI: "http://same.test/a", Depth: 5}, {URI: "http://same.test/a", Depth: 1}, {URI: "http://same.test/b", Depth: 1}}
	require.NoError(t, s.StageDiscovery(ctx, "mixed-terminal-paths", requests))
	count, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
}

func TestAdmissionCapacityPredictionMatchesAuthoritativeUpdate(t *testing.T) {
	states := []string{"pending", "reserved", "retry_wait", "published", "trap_parked", "completed", "failed", "dedup", "excluded"}
	for _, state := range states {
		for _, samePolicy := range []bool{false, true} {
			for _, path := range []struct{ depth, hops int }{{10, 1}, {3, 2}, {4, 2}, {0, 3}} {
				t.Run(fmt.Sprintf("%s/%v/%d/%d", state, samePolicy, path.depth, path.hops), func(t *testing.T) {
					s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 4096})
					require.NoError(t, err)
					defer s.Close()
					c := Candidate{State: state, Sequence: 1, Request: message.FetcherRequest{URI: "http://capacity.test/", Host: "capacity.test", Depth: 4, Hops: 2}}
					switch state {
					case "completed", "failed", "dedup", "excluded":
						c.Terminal = 1
					}
					if samePolicy {
						c.ExclusionPolicy = s.exclusionPolicy
					} else {
						c.ExclusionPolicy = "previous-policy"
					}
					require.NoError(t, s.update(func(tx *badger.Txn) error {
						if err := write(tx, "u/"+c.Request.URI, c); err != nil {
							return err
						}
						if err := write(tx, "meta/pending", 0); err != nil {
							return err
						}
						if err := write(tx, "meta/reserved", 1); err != nil {
							return err
						}
						return write(tx, "site_pending/capacity.test", 0)
					}))
					e := discoveryEntry{request: message.FetcherRequest{URI: c.Request.URI, Depth: path.depth, Hops: path.hops}}
					known := map[string]bool{}
					require.NoError(t, s.view(func(tx *badger.Txn) error { return s.classifyAdmissionCapacity(tx, &e, known) }))
					expected := admissionEntryNeedsSlot(e, known)
					used := false
					require.NoError(t, s.update(func(tx *badger.Txn) error { return s.admitTx(tx, e.request, &used) }))
					require.Equal(t, used, expected)
				})
			}
		}
	}
}
