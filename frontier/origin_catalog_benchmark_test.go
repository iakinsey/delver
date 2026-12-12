package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

// This isolates metadata selection. It does not substitute for the full
// publication/pipeline comparisons or establish useful HTML throughput.
func BenchmarkOriginCatalogSelection(b *testing.B) {
	for _, layout := range []string{"compact", "origin", "workbench"} {
		b.Run(layout, func(b *testing.B) {
			db, e := badger.Open(frontierOptions(filepath.Join(b.TempDir(), "catalog"), 64))
			require.NoError(b, e)
			b.Cleanup(func() { require.NoError(b, db.Close()) })
			m := &originCatalogModel{db: db, compactOnly: layout == "compact"}
			policy, e := protection.Open(filepath.Join(b.TempDir(), "policy.sqlite"))
			require.NoError(b, e)
			b.Cleanup(func() { require.NoError(b, policy.Close()) })
			m.policy = policy
			entries := make([]protection.Entry, 1000)
			for n := range entries {
				entries[n] = protection.Entry{Domain: true, Value: fmt.Sprintf("blocked-%04d.test", n)}
			}
			require.NoError(b, policy.Update(policy.Configuration().Revision, []protection.List{{ID: "fixture", Name: "Fixture", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, policy.Configuration().Rules))

			if layout == "workbench" {
				m.workbench = &catalogWorkbench{}
			}
			for start := 0; start < 100000; start += 128 {
				require.NoError(b, db.Update(func(tx *badger.Txn) error {
					rows := make([]Candidate, 0, 128)
					for n := start; n < min(start+128, 100000); n++ {
						rows = append(rows, catalogCandidate(int64(n+1), originProbeURI(n/100, "pending", n), n%5))
					}
					return m.putBatch(tx, rows, 100)
				}))
			}
			for origin := 0; origin < 950; origin++ {
				require.NoError(b, db.Update(func(tx *badger.Txn) error {
					return m.cool(tx, originProbeURI(origin, "pending", origin*100), 200, 100)
				}))
			}
			// Complete the logical scan for A; B/C start at ready origins.
			scanLimit := 100000
			rows, _, e := m.candidates(context.Background(), "host_diverse", 0, 100, 24, scanLimit, nil)
			require.NoError(b, e)
			require.Len(b, rows, 24)
			b.ReportAllocs()
			b.ResetTimer()
			inspected := 0
			for n := 0; n < b.N; n++ {
				rows, count, e := m.candidates(context.Background(), "host_diverse", 0, 100, 24, scanLimit, nil)
				require.NoError(b, e)
				require.Len(b, rows, 24)
				inspected += count
			}
			b.StopTimer()
			b.ReportMetric(float64(inspected)/float64(b.N), "keys/query")
		})
	}
}
