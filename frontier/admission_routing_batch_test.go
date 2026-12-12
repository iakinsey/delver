package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestMixedRouteProgressDoesNotDisableAdmissionBatch(t *testing.T) {
	for _, capacity := range []int{1, 127, 2000} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			s := repeatedTestStore(t, repetition.Default())
			s.params.MaxPending = capacity
			ctx := context.Background()
			rows := []message.FetcherRequest{}
			for i := 0; i < 128; i++ {
				rows = append(rows, message.FetcherRequest{URI: fmt.Sprintf("http://batch-%03d.test/", i)})
			}
			require.NoError(t, s.StageDiscovery(ctx, "normal", rows))
			key := []byte(fmt.Sprintf("repeated/ready/1/%064x/00000000", 0))
			require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set(key, nil) }))
			require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Delete(key) }))
			if capacity == 1 {
				require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "repeated/stage_step", uint64(99)) }))
			}
			before := s.db.MaxVersion()
			n, err := s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, min(127, capacity), n)
			t.Logf("admission and acknowledgment commits=%d for %d live records plus routing progress", s.db.MaxVersion()-before, n)
			require.LessOrEqual(t, s.db.MaxVersion()-before, uint64(2), "routing-only progress forced per-record synchronous admissions")
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, n, counts["pending_and_active"])
			require.EqualValues(t, 128-n, counts["deferred_discoveries"])
			// Unconsumed eligible records and the delivery receipt survive replay.
			require.NoError(t, s.StageDiscovery(ctx, "normal", rows))
			after, err := s.Counts()
			require.NoError(t, err)
			require.Equal(t, counts, after)
		})
	}
}
