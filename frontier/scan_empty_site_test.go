package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestScanSkipsCompletedSiteHistory(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			p := StoreParams{Path: t.TempDir()}
			if repeated {
				r := repetition.Default()
				p.RepeatedPages = &r
			}
			s, err := OpenStore(p)
			require.NoError(t, err)
			defer s.Close()
			ctx := context.Background()
			// Simulate physical scheduling tombstones retained after completed work. No live
			// candidate belongs to this site; the authoritative pending count is absent.
			for base := 0; base < 512; base += 64 {
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					for n := base; n < base+64; n++ {
						for _, prefix := range []string{"hs/", "fhs/"} {
							key := fmt.Sprintf("%sa.test/%010d/%020d/http://a.test/%d", prefix, 0, n, n)
							if err := tx.Delete([]byte(key)); err != nil {
								return err
							}
						}
					}
					return nil
				}))
			}
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://z.test/"}))
			page, err := s.ScanCandidates(ctx, "host_diverse", ScanCursor{}, 4)
			require.NoError(t, err)
			require.Len(t, page.Candidates, 1, "completed-site history consumed the entire bounded refill")
			require.Equal(t, "http://z.test/", page.Candidates[0].Request.URI)
			require.LessOrEqual(t, page.Inspected, 4)
			// A newly admitted sibling revives the same site: no stale empty-site cache.
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://fresh.a.test/"}))
			page, err = s.ScanCandidates(ctx, "host_diverse", ScanCursor{}, 1024)
			require.NoError(t, err)
			found := false
			for _, c := range page.Candidates {
				if c.Request.Host == "fresh.a.test" {
					found = true
				}
			}
			require.True(t, found)
		})
	}
}

func BenchmarkHostScanCompletedHistory(b *testing.B) {
	for _, count := range []int{10000, 100000, 1000000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			settings := repetition.Default()
			s, err := OpenStore(StoreParams{Path: b.TempDir(), RepeatedPages: &settings})
			require.NoError(b, err)
			defer s.Close()
			for base := 0; base < count; base += 128 {
				require.NoError(b, s.update(func(tx *badger.Txn) error {
					for n := base; n < min(base+128, count); n++ {
						key := fmt.Sprintf("hs/a.test/%010d/%020d/http://a.test/%d", 0, n, n)
						if err := tx.Delete([]byte(key)); err != nil {
							return err
						}
					}
					return nil
				}))
			}
			require.NoError(b, s.Admit(context.Background(), message.FetcherRequest{URI: "http://a.test/ready", Depth: 1}))
			for _, physical := range []bool{true, false} {
				b.Run(fmt.Sprintf("physical=%v", physical), func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						cursor := ScanCursor{}
						for {
							page, err := s.scanRepeatedCandidates(context.Background(), "host_diverse", cursor, 4096, physical)
							require.NoError(b, err)
							if len(page.Candidates) > 0 {
								break
							}
							require.False(b, page.Complete)
							cursor = page.Cursor
						}
					}
				})
			}
		})
	}
}

func TestCurrentIndexScanMatchesPhysicalSweep(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	confirmRepeatedFixture(t, s)
	maintainRepeated(t, s)
	ctx := context.Background()
	for n := 0; n < 40; n++ {
		origin := ""
		if n%2 == 0 {
			origin = "http://mirror-0.test/"
		}
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%d.test/p-%03d", n%5, n), Origin: origin, Depth: n % 4}))
	}
	for base := 0; base < 512; base += 64 {
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			for n := base; n < base+64; n++ {
				for _, repeated := range []bool{false, true} {
					c := Candidate{Repeated: repeated, Sequence: int64(n), Request: message.FetcherRequest{URI: fmt.Sprintf("http://site-%d.test/gone-%d", n%5, n), Host: fmt.Sprintf("site-%d.test", n%5), Depth: n % 4}}
					for _, key := range schedulingKeys(c) {
						if err := tx.Delete([]byte(key)); err != nil {
							return err
						}
					}
				}
			}
			return nil
		}))
	}
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		collect := func(physical bool) map[bool][]string {
			out := map[bool][]string{}
			cursor := ScanCursor{}
			for n := 0; n < 200; n++ {
				page, err := s.scanRepeatedCandidates(ctx, strategy, cursor, 16, physical)
				require.NoError(t, err)
				for _, c := range page.Candidates {
					out[c.Repeated] = append(out[c.Repeated], c.Request.URI)
				}
				if page.Complete {
					return out
				}
				cursor = page.Cursor
			}
			t.Fatal("scan failed to complete")
			return nil
		}
		require.Equal(t, collect(true), collect(false), strategy)
	}
}

func TestEmptySchedulingCountersSkipHistoricalRecoveryKeys(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			p := retryParams(t.TempDir())
			if repeated {
				r := repetition.Default()
				p.RepeatedPages = &r
			}
			s, err := OpenStore(p)
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.update(func(tx *badger.Txn) error {
				for _, key := range []string{"meta/reserved", "meta/retry_pending"} {
					if err := write(tx, key, int64(0)); err != nil {
						return err
					}
				}
				for n := 0; n < 128; n++ {
					for _, prefix := range []string{"reserved/", "retry_ready/"} {
						key := fmt.Sprintf("%s%020d/http://gone.test/%d", prefix, n, n)
						if err := tx.Delete([]byte(key)); err != nil {
							return err
						}
					}
				}
				return nil
			}))
			require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://ready.test/"}))
			page, err := s.ScanCandidates(context.Background(), "breadth_first", ScanCursor{}, 4)
			require.NoError(t, err)
			require.True(t, page.Cursor.Done[0])
			// Delayed-retry count is not a ready-retry count; never use it to skip that stream.
			require.Len(t, page.Candidates, 1)
			// The zero is not cached across snapshots: new recovery work is read.
			c, err := s.Reserve(context.Background(), page.Candidates[0])
			require.NoError(t, err)
			next, err := s.ScanCandidates(context.Background(), "breadth_first", ScanCursor{}, 1024)
			require.NoError(t, err)
			found := false
			for _, row := range next.Candidates {
				if row.Request.RequestID == c.Request.RequestID {
					found = true
				}
			}
			require.True(t, found)
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				empty, err := emptySchedulingCounter(tx, "meta/legacy_missing")
				require.NoError(t, err)
				require.False(t, empty)
				return nil
			}))
		})
	}
}

func TestReadyRetrySurvivesEmptyDelayedCounter(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			p := retryParams(t.TempDir())
			if repeated {
				r := repetition.Default()
				p.RepeatedPages = &r
			}
			s, err := OpenStore(p)
			require.NoError(t, err)
			defer s.Close()
			c := reserveURL(t, s, "http://retry.test/")
			require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "timeout"}))
			time.Sleep(60 * time.Millisecond)
			require.NoError(t, s.DrainRetries(context.Background(), 128))
			counts, err := s.Counts()
			require.NoError(t, err)
			require.Zero(t, counts["retry_pending"])
			page, err := s.ScanCandidates(context.Background(), "host_diverse", ScanCursor{}, 1024)
			require.NoError(t, err)
			require.Len(t, page.Candidates, 1)
			require.Equal(t, 1, page.Candidates[0].Request.Attempt)
		})
	}
}
