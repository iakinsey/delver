package frontier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestFamilyCodecLosslessMixedAndCorruption(t *testing.T) {
	value := map[string]interface{}{"integer": json.Number("18446744073709551615"), "evidence": string(bytes.Repeat([]byte("synthetic family evidence "), 500))}
	raw, e := json.Marshal(value)
	require.NoError(t, e)
	encoded, e := encodeFamily(raw)
	require.NoError(t, e)
	require.Less(t, len(encoded), len(raw)/2)
	decoded, e := decodeFamily(encoded)
	require.NoError(t, e)
	require.Equal(t, raw, decoded)
	decoded, e = decodeFamily(raw)
	require.NoError(t, e)
	require.Equal(t, raw, decoded)
	for _, bad := range [][]byte{encoded[:5], append([]byte{0xd7, 'D', 'F', 9}, encoded[4:]...), encoded[:len(encoded)-4]} {
		_, e = decodeFamily(bad)
		require.Error(t, e)
	}
}
func TestReclamationKeepsCompleteLogicalSnapshot(t *testing.T) {
	p := StoreParams{Path: t.TempDir(), Retention: DefaultRetention()}
	p.Retention.CompletedFor = 0
	p.Retention.FailedFor = 0
	p.Retention.DedupFor = 0
	p.Reclamation = Reclamation{Lifetime(time.Second), Lifetime(30 * time.Second), 128}
	s, e := OpenStore(p)
	require.NoError(t, e)
	defer s.Close()
	payload := make([]byte, 8192)
	random := rand.New(rand.NewSource(17))
	for revision := 0; revision < 50; revision++ {
		require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
			for key := 0; key < 100; key++ {
				random.Read(payload)
				if e := tx.Set([]byte(fmt.Sprintf("fixture/%04d", key)), payload); e != nil {
					return e
				}
			}
			return nil
		}))
		if revision%5 == 4 {
			require.NoError(t, s.Close())
			s, e = OpenStore(p)
			require.NoError(t, e)
		}
	}
	require.NoError(t, s.Close())
	s, e = OpenStore(p)
	require.NoError(t, e)
	defer s.Close()
	require.NoError(t, s.db.Flatten(1))
	var before bytes.Buffer
	a, e := s.Audit(context.Background(), &before, nil)
	require.NoError(t, e)
	require.Eventually(t, func() bool {
		require.NoError(t, s.Reclaim(context.Background()))
		return s.ReclamationStats().Files > 1
		// The work budget is checked between atomic file rewrites. Race-enabled
		// package suites can contend for disk/CPU beyond a three-second wall clock.
	}, time.Duration(p.Reclamation.Budget)+time.Second, 100*time.Millisecond)
	var after bytes.Buffer
	b, e := s.Audit(context.Background(), &after, nil)
	require.NoError(t, e)
	require.Equal(t, a.LogicalSHA256, b.LogicalSHA256)
	require.Equal(t, a.LiveKeys, b.LiveKeys)
	stats := s.ReclamationStats()
	require.Greater(t, stats.Files, int64(1))
	require.Greater(t, stats.ReclaimedBytes, int64(8<<20))
	require.False(t, stats.Running)
	t.Logf("reclamation measured: files=%d reclaimed_allocated_bytes=%d before_allocated_bytes=%d after_allocated_bytes=%d duration_ns=%d live_keys=%d logical_sha256=%s", stats.Files, stats.ReclaimedBytes, stats.BeforeBytes, stats.AfterBytes, stats.DurationNS, a.LiveKeys, a.LogicalSHA256)
	require.NoError(t, s.Maintain(context.Background(), time.Now()))
	require.NoError(t, s.Close())
	require.Error(t, s.Reclaim(context.Background()))
}
func TestReclamationValidationAndCancellation(t *testing.T) {
	for _, r := range []Reclamation{{Lifetime(time.Millisecond), Lifetime(time.Second), 1}, {Lifetime(time.Second), Lifetime(time.Minute), 1}, {Lifetime(time.Second), Lifetime(time.Second), 129}} {
		require.Error(t, r.Resolve())
	}
	s, e := OpenStore(StoreParams{Path: t.TempDir(), Retention: DefaultRetention()})
	require.NoError(t, e)
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, s.Reclaim(ctx), context.Canceled)
	var out bytes.Buffer
	_, e = s.Audit(ctx, &out, nil)
	require.ErrorIs(t, e, context.Canceled)
}

func TestAuditPreservesReceiptAndProvenanceDistinctions(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	requests := []message.FetcherRequest{{URI: "http://fixture.test/a", Depth: 2}, {URI: "http://fixture.test/a", Depth: 1, Origin: "http://independent.test/"}, {URI: "http://fixture.test/b"}}
	require.NoError(t, s.StageDiscovery(context.Background(), "delivery", requests))
	var stream bytes.Buffer
	summary, e := s.Audit(context.Background(), &stream, nil)
	require.NoError(t, e)
	require.EqualValues(t, 3, summary.StagedRecords)
	require.NotContains(t, stream.String(), "fixture.test")
	decoder := json.NewDecoder(&stream)
	var receipt string
	staged := 0
	for decoder.More() {
		var row map[string]interface{}
		require.NoError(t, decoder.Decode(&row))
		if row["kind"] != "staged" {
			continue
		}
		staged++
		if receipt == "" {
			receipt = row["receipt_hash"].(string)
		}
		require.Equal(t, receipt, row["receipt_hash"])
		require.Equal(t, true, row["normal"])
	}
	require.Equal(t, 3, staged)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, e = s.Audit(ctx, io.Discard, nil)
	require.ErrorIs(t, e, context.Canceled)
}

func TestCompressedFamilyEvidenceParticipatesInPurgeVerification(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	family := TrapFamily{ID: "fixture", Destinations: []string{"blocked.test"}, Signature: make([]uint64, 10000), SitePatterns: map[string][]uint64{"blocked.test": {1, 2}}}
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return write(tx, "trap/family/fixture", family) }))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		item, e := tx.Get([]byte("trap/family/fixture"))
		require.NoError(t, e)
		return item.Value(func(b []byte) error { require.Equal(t, byte(0xd7), b[0]); return nil })
	}))
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	require.Error(t, s.VerifyNoMatches(context.Background(), match))
	require.NoError(t, s.PurgeMatching(context.Background(), match))
	require.NoError(t, s.VerifyNoMatches(context.Background(), match))
}

func TestUnchangedFamilyDoesNotCreateNewVersion(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	value := map[string]interface{}{"window": strings.Repeat("synthetic bounded family observation ", 1000)}
	raw, e := json.Marshal(value)
	require.NoError(t, e)
	one, e := encodeFamily(raw)
	require.NoError(t, e)
	two, e := encodeFamily(raw)
	require.NoError(t, e)
	require.Equal(t, one, two)
	var version uint64
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return write(tx, "trap/family/fixture", value) }))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		i, e := tx.Get([]byte("trap/family/fixture"))
		if e == nil {
			version = i.Version()
		}
		return e
	}))
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return write(tx, "trap/family/fixture", value) }))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		i, e := tx.Get([]byte("trap/family/fixture"))
		if e == nil {
			require.Equal(t, version, i.Version())
		}
		return e
	}))
}
