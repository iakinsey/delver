package frontier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func catalogWritesAt(t testing.TB, s *Store, version uint64) []string {
	t.Helper()
	var keys []string
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.AllVersions, opts.PrefetchValues = true, false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if it.Item().Version() == version {
				keys = append(keys, string(it.Item().KeyCopy(nil)))
			}
		}
		return nil
	}))
	return keys
}

func TestNativePendingMetadataDoesNotRewriteScheduling(t *testing.T) {
	ctx := context.Background()
	s := admissionStore(t, StoreParams{})
	for i := 0; i < 32; i++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://origin.test/%02d", i), Depth: i % 4}))
	}
	activateOriginFixture(t, s)
	var candidate Candidate
	var id uint64
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		model := originCatalogModel{}
		var err error
		id, candidate, err = model.lookupCandidate(tx, "http://origin.test/00")
		return err
	}))
	for _, field := range []string{"origins", "normal", "hops", "generation", "failure"} {
		t.Run(field, func(t *testing.T) {
			switch field {
			case "origins":
				candidate.Origins = []int64{11, 12, 13}
			case "normal":
				candidate.NormalPinned = !candidate.NormalPinned
			case "hops":
				candidate.Request.Hops++
			case "generation":
				candidate.Request.FrontierGeneration = "synthetic-next-generation"
			case "failure":
				candidate.LastFailure = "synthetic failure metadata"
			}
			require.NoError(t, s.update(func(tx *badger.Txn) error { return s.writeCandidate(tx, candidate) }))
			require.Equal(t, []string{string(catalogID("mc/url/", id))}, catalogWritesAt(t, s, s.db.MaxVersion()))
			for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
				page, err := s.ScanCandidates(ctx, strategy, ScanCursor{}, 128)
				require.NoError(t, err)
				require.NotEmpty(t, page.Candidates)
			}
		})
	}
}

func BenchmarkNativePendingMetadata(b *testing.B) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: b.TempDir(), MaxPending: 4096})
	require.NoError(b, err)
	defer s.Close()
	for i := 0; i < 1024; i++ {
		require.NoError(b, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://origin.test/%04d", i), Depth: i % 8}))
	}
	activateOriginFixture(b, s)
	rows, _, err := s.Pending(ctx, "", 1024)
	require.NoError(b, err)
	require.Len(b, rows, 1024)
	b.ReportAllocs()
	b.ResetTimer()
	started := time.Now()
	for i := 0; i < b.N; i++ {
		c := rows[i%len(rows)]
		c.Origins = []int64{int64(i + 1)}
		require.NoError(b, s.update(func(tx *badger.Txn) error { return s.writeCandidate(tx, c) }))
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/time.Since(started).Seconds(), "metadata-updates/s")
}
