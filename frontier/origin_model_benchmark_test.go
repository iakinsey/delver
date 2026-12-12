package frontier

// This is an isolated scheduling-model probe, not a replacement FrontierStore.
// It compares immutable ready-work lookup on the same candidate snapshot.
// Mutation, ordering updates, receipts, recovery, and migration remain separate
// acceptance requirements. No prototype path is included in production builds.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type originModelProbe struct {
	db     *badger.DB
	policy *protection.Policy
}

func originProbeKey(prefix byte, id uint64) []byte {
	key := make([]byte, 9)
	key[0] = prefix
	binary.BigEndian.PutUint64(key[1:], id)
	return key
}
func originProbeHost(origin int) string {
	return fmt.Sprintf("origin-%06d-%s.test", origin, strings.Repeat("h", 47))
}
func originProbeURI(origin int, kind string, serial int) string {
	return fmt.Sprintf("http://%s/%s/%s/%06d", originProbeHost(origin), kind, strings.Repeat("p", 28), serial)
}
func originProbeID(host string) (uint64, error) {
	value, _, _ := strings.Cut(strings.TrimPrefix(host, "origin-"), "-")
	return strconv.ParseUint(value, 10, 64)
}
func originProbeReadyKey(c Candidate, origin uint64) []byte {
	key := append([]byte{'r'}, []byte(site.Key(c.Request.URI))...)
	key = append(key, 0)
	rank := make([]byte, 24)
	binary.BigEndian.PutUint64(rank, uint64(c.Request.Depth))
	binary.BigEndian.PutUint64(rank[8:], uint64(c.Sequence))
	binary.BigEndian.PutUint64(rank[16:], origin)
	return append(key, rank...)
}
func buildOriginModelProbe(tb testing.TB, origins, perOrigin, history int) (*Store, *originModelProbe) {
	tb.Helper()
	ctx := context.Background()
	settings := repetition.Default()
	root := tb.TempDir()
	s, err := OpenStore(StoreParams{Path: filepath.Join(root, "current"), RepeatedPages: &settings, MaxPending: origins*perOrigin + 3, MaxPendingPerOrigin: perOrigin + 1})
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, s.Close()) })
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, policy.Close()) })
	s.SetProtection(policy)
	if history > 0 {
		// Retain historical versions deliberately: audits and long readers must
		// not turn historical scheduling state into a dispatch scan.
		pinned := s.db.NewTransaction(false)
		tb.Cleanup(pinned.Discard)
	}
	// Historical scheduling deletions are interleaved inside live site groups.
	// A single global first/last-key bound cannot skip these interior ranges.
	for base := 0; base < history; base += 128 {
		require.NoError(tb, s.update(func(tx *badger.Txn) error {
			for n := base; n < min(base+128, history); n++ {
				host := originProbeHost(n % origins)
				c := Candidate{Sequence: int64(n + 1), Request: message.FetcherRequest{URI: originProbeURI(n%origins, "history", n), Host: host}}
				if err := schedule(tx, c, true); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	require.NoError(tb, s.update(func(tx *badger.Txn) error { return write(tx, "meta/sequence", history) }))
	requests := make([]message.FetcherRequest, 0, 128)
	batch := 0
	flush := func() {
		if len(requests) == 0 {
			return
		}
		require.NoError(tb, s.StageDiscovery(ctx, fmt.Sprintf("origin-model-%d", batch), requests))
		_, err := s.DrainDiscovery(ctx, 128)
		require.NoError(tb, err)
		requests = requests[:0]
		batch++
	}
	for origin := 0; origin < origins; origin++ {
		for n := 0; n < perOrigin; n++ {
			requests = append(requests, message.FetcherRequest{URI: originProbeURI(origin, "pending", n), Depth: 1, Origin: "http://source.test/" + strings.Repeat("s", 80), ScopeRoot: "http://seed.test/" + strings.Repeat("r", 53)})
			if len(requests) == 128 {
				flush()
			}
		}
	}
	flush()
	coolingOrigins := origins * 19 / 20
	for base := 0; base < coolingOrigins; base += 128 {
		require.NoError(tb, s.update(func(tx *badger.Txn) error {
			for n := base; n < min(base+128, coolingOrigins); n++ {
				if err := write(tx, "cool/"+originProbeHost(n), time.Now().Add(time.Hour).UnixNano()); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	// Include an independently blocked ready origin. Neither lookup may return it.
	_, err = policy.Trigger("http://"+originProbeHost(coolingOrigins)+"/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(tb, err, protection.ErrBlocked)
	db, err := badger.Open(frontierOptions(filepath.Join(root, "prototype"), 64))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, db.Close()) })
	probe := &originModelProbe{db: db, policy: policy}
	if history > 0 {
		pinned := db.NewTransaction(false)
		tb.Cleanup(pinned.Discard)
	}
	// Preserve churn in compact pending indexes too; the probe must not simply
	// compare a historical database with an empty scheduling index.
	for base := 0; base < history; base += 128 {
		require.NoError(tb, db.Update(func(tx *badger.Txn) error {
			for n := base; n < min(base+128, history); n++ {
				for _, prefix := range []byte{'b', 'd'} {
					key := make([]byte, 21)
					key[0] = prefix
					binary.BigEndian.PutUint64(key[1:9], uint64(n%origins))
					binary.BigEndian.PutUint32(key[9:13], 0)
					binary.BigEndian.PutUint64(key[13:], uint64(n+1))
					if err := tx.Delete(key); err != nil {
						return err
					}
				}
			}
			return nil
		}))
	}
	cursor := ""
	for {
		rows, next, e := s.Pending(ctx, cursor, 128)
		require.NoError(tb, e)
		if len(rows) == 0 {
			break
		}
		require.NoError(tb, db.Update(func(tx *badger.Txn) error {
			for _, c := range rows {
				id := uint64(c.Sequence)
				origin, e := originProbeID(c.Request.Host)
				if e != nil {
					return e
				}
				raw, e := json.Marshal(c)
				if e != nil {
					return e
				}
				if e = tx.Set(originProbeKey('u', id), raw); e != nil {
					return e
				}
				hash := sha256.Sum256([]byte(c.Request.URI))
				hashKey := append([]byte{'h'}, hash[:]...)
				// The full URI remains in the ID record, allowing collision verification.
				idValue := make([]byte, 8)
				binary.BigEndian.PutUint64(idValue, id)
				if e = tx.Set(hashKey, idValue); e != nil {
					return e
				}
				for _, prefix := range []byte{'b', 'd'} {
					key := make([]byte, 21)
					key[0] = prefix
					binary.BigEndian.PutUint64(key[1:9], origin)
					binary.BigEndian.PutUint32(key[9:13], uint32(c.Request.Depth))
					binary.BigEndian.PutUint64(key[13:], id)
					if e = tx.Set(key, idValue); e != nil {
						return e
					}
				}
				headerKey := originProbeKey('o', origin)
				better := true
				var previous Candidate
				if item, e := tx.Get(headerKey); e == nil {
					raw, e := item.ValueCopy(nil)
					if e != nil {
						return e
					}
					oldID := binary.BigEndian.Uint64(raw)
					oldDepth := binary.BigEndian.Uint64(raw[8:])
					better = uint64(c.Request.Depth) < oldDepth || uint64(c.Request.Depth) == oldDepth && id < oldID
					previous = Candidate{Sequence: int64(oldID), Request: message.FetcherRequest{URI: c.Request.URI, Depth: int(oldDepth)}}
				} else if e != badger.ErrKeyNotFound {
					return e
				}
				if better {
					header := make([]byte, 16)
					binary.BigEndian.PutUint64(header, id)
					binary.BigEndian.PutUint64(header[8:], uint64(c.Request.Depth))
					if e = tx.Set(headerKey, header); e != nil {
						return e
					}
					if origin >= uint64(coolingOrigins) {
						if previous.Sequence != 0 {
							if e = tx.Delete(originProbeReadyKey(previous, origin)); e != nil {
								return e
							}
						}
						if e = tx.Set(originProbeReadyKey(c, origin), idValue); e != nil {
							return e
						}
					}
				}
			}
			return nil
		}))
		cursor = next
		if next == "" {
			break
		}
	}
	return s, probe
}
func (p *originModelProbe) candidates(limit int) ([]Candidate, int, error) {
	rows := make([]Candidate, 0, limit)
	inspected := 0
	seenSites := map[string]bool{}
	err := p.db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte{'r'}
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte{'r'}); it.ValidForPrefix([]byte{'r'}) && len(rows) < limit; it.Next() {
			inspected++
			raw, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			id := binary.BigEndian.Uint64(raw)
			var c Candidate
			item, err := tx.Get(originProbeKey('u', id))
			if err != nil {
				return err
			}
			if err = item.Value(func(b []byte) error { return json.Unmarshal(b, &c) }); err != nil {
				return err
			}
			if err = p.policy.Check(c.Request.URI); err == protection.ErrBlocked {
				continue
			} else if err != nil {
				return err
			}
			canonical := site.Key(c.Request.URI)
			if seenSites[canonical] {
				continue
			}
			seenSites[canonical] = true
			rows = append(rows, c)
		}
		return nil
	})
	return rows, inspected, err
}
func currentOriginProbeCandidates(s *Store, limit int) ([]Candidate, int, error) {
	rows := make([]Candidate, 0, limit)
	cursor := ScanCursor{}
	inspected := 0
	for {
		page, err := s.ScanPublicationCandidates(context.Background(), "host_diverse", cursor, 4096, func(message.FetcherRequest) (bool, error) { return true, nil })
		if err != nil {
			return nil, inspected, err
		}
		inspected += page.Inspected
		rows = append(rows, page.Candidates...)
		if len(rows) >= limit || page.Complete {
			break
		}
		cursor = page.Cursor
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, inspected, nil
}
func TestOriginModelLookupPrototypeMatchesCurrentSnapshot(t *testing.T) {
	s, p := buildOriginModelProbe(t, 100, 4, 1000)
	want, _, err := currentOriginProbeCandidates(s, 4)
	require.NoError(t, err)
	got, _, err := p.candidates(4)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Len(t, got, 4)
}
func BenchmarkOriginModelLookupPrototype(b *testing.B) {
	for _, history := range []int{0, 100000, 1000000} {
		b.Run(fmt.Sprint(history), func(b *testing.B) {
			s, p := buildOriginModelProbe(b, 1000, 100, history)
			for _, prototype := range []bool{false, true} {
				b.Run(fmt.Sprintf("prototype=%v", prototype), func(b *testing.B) {
					inspected := 0
					b.ReportAllocs()
					b.ResetTimer()
					for n := 0; n < b.N; n++ {
						var rows []Candidate
						var count int
						var err error
						if prototype {
							rows, count, err = p.candidates(24)
						} else {
							rows, count, err = currentOriginProbeCandidates(s, 24)
						}
						require.NoError(b, err)
						require.Len(b, rows, 24)
						inspected += count
					}
					b.StopTimer()
					b.ReportMetric(float64(inspected)/float64(b.N), "keys/query")
				})
			}
		})
	}
}

func TestOriginModelLookupPrototypeKeepsCanonicalSiteCredit(t *testing.T) {
	s, p := buildOriginModelProbe(t, 100, 4, 1000)
	uris := []string{"http://root.shared.test/page", "http://sibling.shared.test/page"}
	for n, uri := range uris {
		require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: uri, Depth: 3 - n*2}))
	}
	for n, uri := range uris {
		var c Candidate
		require.NoError(t, s.view(func(tx *badger.Txn) error { return read(tx, "u/"+uri, &c) }))
		require.NoError(t, p.db.Update(func(tx *badger.Txn) error {
			raw, err := json.Marshal(c)
			if err != nil {
				return err
			}
			id := uint64(c.Sequence)
			if err = tx.Set(originProbeKey('u', id), raw); err != nil {
				return err
			}
			value := make([]byte, 8)
			binary.BigEndian.PutUint64(value, id)
			return tx.Set(originProbeReadyKey(c, uint64(1000+n)), value)
		}))
	}
	want, _, err := currentOriginProbeCandidates(s, 10)
	require.NoError(t, err)
	got, _, err := p.candidates(10)
	require.NoError(t, err)
	require.Equal(t, want, got)
	count := 0
	for _, c := range got {
		if site.Key(c.Request.URI) == "shared.test" {
			count++
			require.Equal(t, uris[1], c.Request.URI)
		}
	}
	require.Equal(t, 1, count)
}
