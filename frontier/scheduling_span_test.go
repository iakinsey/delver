package frontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func addSpanHistory(t testing.TB, s *Store, count int) {
	t.Helper()
	for base := 0; base < count; base += 128 {
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			for n := base; n < min(base+128, count); n++ {
				for _, depth := range []int{0, 2} {
					key := fmt.Sprintf("hs/site.test/%010d/%020d/http://site.test/gone-%d", depth, n, n)
					if err := tx.Delete([]byte(key)); err != nil {
						return err
					}
				}
			}
			return nil
		}))
	}
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://site.test/ready", Depth: 1}))
}
func TestNativeSchedulingSpanSkipsHistoricalEndpoints(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			params := StoreParams{Path: t.TempDir()}
			if repeated {
				settings := repetition.Default()
				params.RepeatedPages = &settings
			}
			s, err := OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			addSpanHistory(t, s, 4096)
			ctx := context.Background()
			unbounded, err := s.ScanCandidates(ctx, "host_diverse", ScanCursor{}, 128)
			require.NoError(t, err)
			require.Empty(t, unbounded.Candidates)
			require.False(t, unbounded.Complete)
			page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 128, func(message.FetcherRequest) (bool, error) { return true, nil })
			require.NoError(t, err)
			require.Len(t, page.Candidates, 1)
			require.Equal(t, "http://site.test/ready", page.Candidates[0].Request.URI)
			require.True(t, page.Complete)
			require.Equal(t, 1, page.Inspected)
		})
	}
}
func TestSchedulingSpanRollbackAndOlderSnapshot(t *testing.T) {
	s := admissionStore(t, StoreParams{})
	ctx := context.Background()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://a.test/"}))
	old := s.db.NewTransaction(false)
	defer old.Discard()
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://b.test/"}))
	require.NoError(t, s.rebuildSchedulingSpans(ctx))
	_, known := s.schedulingSpan(old, "hs/")
	require.False(t, known, "a newer rebuilt span must not bound an older snapshot")
	failure := errors.New("synthetic commit failure")
	err := s.update(func(tx *badger.Txn) error {
		c := Candidate{Sequence: 100, Request: message.FetcherRequest{URI: "http://z.test/", Host: "z.test"}}
		if err := s.schedule(tx, c, false); err != nil {
			return err
		}
		return failure
	})
	require.ErrorIs(t, err, failure)
	page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 128, func(message.FetcherRequest) (bool, error) { return true, nil })
	require.NoError(t, err)
	require.Len(t, page.Candidates, 2)
}
func TestSchedulingSpanConcurrentRebuildPreservesInsertions(t *testing.T) {
	s := admissionStore(t, StoreParams{MaxPending: 4096})
	ctx := context.Background()
	var wg sync.WaitGroup
	failures := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for n := 0; n < 200; n++ {
			if e := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%03d.test/", n)}); e != nil {
				failures <- e
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for n := 0; n < 30; n++ {
			s.invalidateSchedulingSpans()
			if e := s.rebuildSchedulingSpans(ctx); e != nil {
				failures <- e
				return
			}
		}
	}()
	wg.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.NoError(t, s.rebuildSchedulingSpans(ctx))
	cursor := ScanCursor{}
	seen := map[string]bool{}
	for n := 0; n < 100; n++ {
		page, err := s.ScanPublicationCandidates(ctx, "host_diverse", cursor, 16, func(message.FetcherRequest) (bool, error) { return true, nil })
		require.NoError(t, err)
		for _, c := range page.Candidates {
			require.False(t, seen[c.Request.URI])
			seen[c.Request.URI] = true
		}
		cursor = page.Cursor
		if page.Complete {
			break
		}
	}
	require.Len(t, seen, 200)
}
func TestProtectionPurgeInvalidatesSchedulingSpans(t *testing.T) {
	s := admissionStore(t, StoreParams{})
	ctx := context.Background()
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	for _, uri := range []string{"http://bad.test/", "http://good.test/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	_, err = policy.Trigger("http://bad.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "bad.test"}}).Matches
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	s.indexSpans.RLock()
	for _, span := range s.indexSpans.spans {
		require.False(t, strings.Contains(span.first, "bad.test"))
		require.False(t, strings.Contains(span.last, "bad.test"))
	}
	s.indexSpans.RUnlock()
	page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 128, func(message.FetcherRequest) (bool, error) { return true, nil })
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.Equal(t, "http://good.test/", page.Candidates[0].Request.URI)
}
func BenchmarkNativeSchedulingSpanHistory(b *testing.B) {
	for _, count := range []int{10000, 100000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			settings := repetition.Default()
			s, err := OpenStore(StoreParams{Path: b.TempDir(), RepeatedPages: &settings})
			require.NoError(b, err)
			defer s.Close()
			addSpanHistory(b, s, count)
			for _, bounded := range []bool{false, true} {
				b.Run(fmt.Sprintf("bounded=%v", bounded), func(b *testing.B) {
					if bounded {
						require.NoError(b, s.rebuildSchedulingSpans(context.Background()))
					} else {
						s.invalidateSchedulingSpans()
					}
					b.ReportAllocs()
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						cursor := ScanCursor{}
						found := false
						for !found {
							page, err := s.ScanPublicationCandidates(context.Background(), "host_diverse", cursor, 4096, func(message.FetcherRequest) (bool, error) { return true, nil })
							require.NoError(b, err)
							found = len(page.Candidates) > 0
							if !found {
								require.False(b, page.Complete)
							}
							cursor = page.Cursor
						}
					}
				})
			}
		})
	}
}

func TestSchedulingSpanKeyMemoryBound(t *testing.T) {
	for _, key := range []string{"hs/site.test/short", "hs/" + strings.Repeat("x", 10000), "hs/" + strings.Repeat("\xff", 10000)} {
		span := boundedSchedulingKey(key)
		require.LessOrEqual(t, len(span.first), 4096)
		require.LessOrEqual(t, len(span.last), 4096)
		require.LessOrEqual(t, span.first, key)
		require.GreaterOrEqual(t, span.last, key)
	}
}

func TestNativeSchedulingSpanPreservesTraversalAndPriorityOrdering(t *testing.T) {
	settings := repetition.Default()
	s := repeatedTestStore(t, settings)
	confirmRepeatedFixture(t, s)
	maintainRepeated(t, s)
	ctx := context.Background()
	for n := 0; n < 48; n++ {
		origin := ""
		if n%2 == 0 {
			origin = "http://mirror-0.test/"
		}
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%d.test/page-%d", n%8, n), Origin: origin, Depth: n % 4}))
	}
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		for n := 0; n < 128; n++ {
			c := Candidate{Repeated: n%2 == 0, Sequence: int64(n + 1000), Request: message.FetcherRequest{URI: fmt.Sprintf("http://site-%d.test/deleted-%d", n%8, n), Host: fmt.Sprintf("site-%d.test", n%8), Depth: n % 4}}
			for _, key := range schedulingKeys(c) {
				if err := tx.Delete([]byte(key)); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		collect := func(bounded bool) map[bool][]string {
			if bounded {
				require.NoError(t, s.rebuildSchedulingSpans(ctx))
			} else {
				s.invalidateSchedulingSpans()
			}
			s.repeatedScanStep.Store(0)
			cursor := ScanCursor{}
			out := map[bool][]string{}
			for n := 0; n < 128; n++ {
				page, err := s.ScanPublicationCandidates(ctx, strategy, cursor, 16, func(message.FetcherRequest) (bool, error) { return true, nil })
				require.NoError(t, err)
				for _, c := range page.Candidates {
					out[c.Repeated] = append(out[c.Repeated], c.Request.URI)
				}
				if page.Complete {
					return out
				}
				cursor = page.Cursor
			}
			t.Fatal("scheduling sweep did not complete")
			return nil
		}
		require.Equal(t, collect(false), collect(true), strategy)
	}
}
