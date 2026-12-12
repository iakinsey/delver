package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// Compare against the retained selector, rather than asserting only that the
// experimental implementations agree with each other.
func TestOriginCatalogOrderingMatchesLegacySelector(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "legacy")})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			for n := 0; n < 96; n++ {
				r := message.FetcherRequest{URI: fmt.Sprintf("http://%s.site-%02d.test/page-%03d", []string{"busy", "ready", "other"}[n%3], n%11, n), Depth: n % 7}
				require.NoError(t, s.Admit(ctx, r))
			}
			all, _, err := s.Pending(ctx, "", 128)
			require.NoError(t, err)
			for _, compact := range []bool{true, false} {
				m := newCatalogFixture(t, compact)
				require.NoError(t, m.db.Update(func(tx *badger.Txn) error { return m.putBatch(tx, all, time.Now().UnixNano()) }))
				for _, constrained := range []bool{false, true} {
					ready := func(uri string) bool {
						return !constrained || !strings.HasPrefix(uri, "http://busy.")
					}
					cursor := ScanCursor{Done: [3]bool{true, true, false}, RepeatedDone: true}
					page, err := s.ScanPublicationCandidates(ctx, strategy, cursor, 4096, func(r message.FetcherRequest) (bool, error) { return ready(r.URI), nil })
					require.NoError(t, err)
					got, _, err := m.candidates(ctx, strategy, 0, time.Now().UnixNano(), 128, 4096, ready)
					require.NoError(t, err)
					ids := func(rows []Candidate) []int64 {
						out := make([]int64, len(rows))
						for n, row := range rows {
							out[n] = row.Sequence
						}
						return out
					}
					require.Equal(t, ids(page.Candidates), ids(got), "compact=%v constrained=%v", compact, constrained)
				}
			}
		})
	}
}
