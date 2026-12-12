package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"github.com/stretchr/testify/require"
	"net/url"
	"testing"
	"time"
)

// This is the deployed pre-partitioning admission loop, retained only for
// same-process baseline comparisons against the corrected native path.
func (s *Store) legacyDrainDiscoveryBench(ctx context.Context, limit int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if limit < 1 {
		return 0, fmt.Errorf("discovery limit must be positive")
	}
	entries := []discoveryEntry{}
	hosts := map[string]int{}
	known := map[string]bool{}
	available := 0
	cursor := ""
	err := s.view(func(tx *badger.Txn) error {
		var staged int64
		if err := repeatedRead(tx, "meta/staged", &staged); err != nil {
			return err
		}
		if staged == 0 {
			return nil
		}
		var pending int
		if err := read(tx, "meta/pending", &pending); err != nil && err != badger.ErrKeyNotFound {
			return err
		}
		available = s.params.MaxPending - pending
		if available <= 0 {
			return nil
		}
		if s.hasRepeated.Load() {
			routed, ready, err := s.repeatedDiscoveryWindow(tx, limit)
			if err != nil {
				return err
			}
			if ready {
				for _, e := range routed {
					if e.stale {
						entries = append(entries, e)
						continue
					}
					uri, err := Normalize(e.request.URI, "")
					if err != nil {
						return err
					}
					e.request.URI = uri
					u, _ := url.Parse(uri)
					e.host = util.SiteKey(u.Host)
					if _, ok := hosts[e.host]; !ok {
						var n int
						if err := repeatedRead(tx, "site_pending/"+e.host, &n); err != nil {
							return err
						}
						hosts[e.host] = s.params.MaxPendingPerOrigin - n
					}
					if _, err := tx.Get([]byte("u/" + uri)); err == nil {
						known[uri] = true
					} else if err != badger.ErrKeyNotFound {
						return err
					}
					entries = append(entries, e)
				}
				return nil
			}
		}
		if err := read(tx, "meta/staged_cursor", &cursor); err != nil && err != badger.ErrKeyNotFound {
			return err
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		scan := func(start, stop string) error {
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte("staged/")) && len(entries) < limit; it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				key := string(it.Item().Key())
				if stop != "" && key >= stop {
					break
				}
				var request message.FetcherRequest
				if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &request) }); err != nil {
					return err
				}
				uri, err := Normalize(request.URI, "")
				if err != nil {
					return err
				}
				request.URI = uri
				u, _ := url.Parse(uri)
				host := util.SiteKey(u.Host)
				if _, ok := hosts[host]; !ok {
					var n int
					if err := read(tx, "site_pending/"+host, &n); err != nil && err != badger.ErrKeyNotFound {
						return err
					}
					hosts[host] = s.params.MaxPendingPerOrigin - n
				}
				if _, err := tx.Get([]byte("u/" + uri)); err == nil {
					known[uri] = true
				} else if err != badger.ErrKeyNotFound {
					return err
				}
				entries = append(entries, discoveryEntry{key: key, request: request, host: host})
			}
			return nil
		}
		if cursor != "" {
			if err := scan(cursor+"\x00", ""); err != nil {
				return err
			}
		}
		if len(entries) < limit {
			stop := ""
			if cursor != "" {
				stop = cursor + "\x00"
			}
			return scan("staged/", stop)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if available <= 0 || len(entries) == 0 {
		return 0, nil
	}
	completed := []discoveryEntry{}
	consumed, deferrals := 0, 0
	last := ""
	attempted := [2]discoveryEntry{}
	var batched map[string]bool
	batchEnd := 0
	for at, e := range entries {
		if at >= batchEnd {
			end := min(len(entries), at+128)
			rows, n := capacityAdmissionWindow(entries[at:end], hosts, available, known)
			batchEnd = at + n
			batched, err = s.batchAdmissions(ctx, rows)
			if err != nil {
				return consumed, err
			}
		}
		if err := ctx.Err(); err != nil {
			return consumed, err
		}
		if available <= 0 {
			break
		}
		last = e.key
		if e.route != "" {
			attempted[e.routeClass] = e
		}
		if e.stale {
			completed = append(completed, e)
			continue
		}
		// Old staged records may predate this policy. Count and remove them in
		// the same acknowledgment transaction, never through per-record admit.
		policyError := s.policy.Check(e.request.URI)
		if policyError != nil && !errors.Is(policyError, protection.ErrBlocked) {
			return consumed, policyError
		}
		if errors.Is(policyError, protection.ErrBlocked) || len(s.params.ExcludedExtensions) > 0 && util.URLFileExcluded(e.request.URI, s.params.ExcludedExtensions) {
			if e.request.Depth < 0 || e.request.Hops < 0 {
				return consumed, fmt.Errorf("negative traversal depth")
			}
			e.excluded = true
			consumed++
			completed = append(completed, e)
			continue
		}
		// Existing records may be duplicates or better paths needing no new slot.
		if hosts[e.host] <= 0 && !known[e.request.URI] {
			deferrals++
			continue
		}
		used, committed := batched[e.key]
		var result error
		if !committed {
			used, result = s.admit(ctx, e.request)
		}
		if result == nil {
			known[e.request.URI] = true
			if used {
				available--
				hosts[e.host]--
			}
			e.noSlot = !used
			consumed++
			completed = append(completed, e)
		} else if errors.Is(result, ErrTrapExcluded) {
			e.parked = true
			completed = append(completed, e)
			consumed++
		} else if errors.Is(result, ErrRejected) {
			e.rejected = true
			completed = append(completed, e)
		} else if errors.Is(result, ErrCapacity) {
			deferrals++
			// Another caller may have filled either limit since our snapshot.
			if err := s.view(func(tx *badger.Txn) error {
				var pending, host int
				if err := read(tx, "meta/pending", &pending); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
				if err := read(tx, "site_pending/"+e.host, &host); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
				available = s.params.MaxPending - pending
				hosts[e.host] = s.params.MaxPendingPerOrigin - host
				return nil
			}); err != nil {
				return consumed, err
			}
		} else {
			return consumed, result
		}
	}
	if err := s.checkpointDiscoveryGuarded(ctx, completed, cursor, last, deferrals, attempted[:]...); err != nil {
		return consumed, err
	}
	return consumed, nil
}

func BenchmarkMixedExcludedAdmission(b *testing.B) {
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%v", legacy), func(b *testing.B) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: b.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 4096})
			require.NoError(b, err)
			defer s.Close()
			for n := 0; n < 127; n++ {
				require.NoError(b, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://ready-%03d.test/", n), Depth: b.N + 1}))
			}
			for n := 0; n < b.N; n++ {
				requests := []message.FetcherRequest{{URI: "http://trap.test/new", Depth: 1}}
				for i := 0; i < 127; i++ {
					requests = append(requests, message.FetcherRequest{URI: fmt.Sprintf("http://ready-%03d.test/", i), Depth: b.N - n})
				}
				require.NoError(b, s.StageDiscovery(ctx, fmt.Sprintf("batch-%d", n), requests))
			}
			require.NoError(b, s.update(func(tx *badger.Txn) error { return write(tx, "trap/blocked/trap.test", TrapDecision{}) }))
			version := s.db.MaxVersion()
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				var count int
				if legacy {
					count, err = s.legacyDrainDiscoveryBench(ctx, 128)
				} else {
					count, err = s.DrainDiscovery(ctx, 128)
				}
				require.NoError(b, err)
				require.Equal(b, 128, count)
			}
			b.StopTimer()
			b.ReportMetric(float64(s.db.MaxVersion()-version)/float64(b.N), "commits/batch")
		})
	}
}

// A saturated site's completed history must not turn a bounded maintenance
// pass into hundreds of failed transactions. No fetch-throughput claim is made
// from this CPU/transaction-overhead fixture.
func BenchmarkCompletedReopenHeadroom(b *testing.B) {
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%v", legacy), func(b *testing.B) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: b.TempDir(), MaxPending: 4096, MaxPendingPerOrigin: 4096, OriginDelay: Lifetime(time.Nanosecond)})
			require.NoError(b, err)
			defer s.Close()
			requests := []message.FetcherRequest{}
			for n := 0; n < 128; n++ {
				uri := fmt.Sprintf("http://same.test/%03d", n)
				require.NoError(b, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 5}))
				rows, err := s.Candidates(ctx, "breadth_first", "", 128)
				require.NoError(b, err)
				require.Len(b, rows, 1)
				c, err := s.Reserve(ctx, rows[0])
				require.NoError(b, err)
				require.NoError(b, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
				requests = append(requests, message.FetcherRequest{URI: uri, Depth: 1})
			}
			s.params.MaxPendingPerOrigin = 1
			require.NoError(b, s.Admit(ctx, message.FetcherRequest{URI: "http://same.test/active"}))
			for n := 0; n < 20; n++ {
				require.NoError(b, s.StageDiscovery(ctx, fmt.Sprintf("terminal-backlog-%d", n), requests))
			}
			c, err := flow.New(ctx, "headroom-bench", flow.Default(), nil)
			require.NoError(b, err)
			defer c.Close()
			s.SetFlow(c)
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				var count int
				if legacy {
					count, err = s.legacyDrainDiscoveryBench(ctx, 128)
				} else {
					count, err = s.DrainDiscovery(ctx, 128)
				}
				require.NoError(b, err)
				require.Zero(b, count)
			}
			b.StopTimer()
			b.ReportMetric(float64(c.Snapshot().Counters["storage_operations"])/float64(b.N), "transactions-and-views/pass")
		})
	}
}
