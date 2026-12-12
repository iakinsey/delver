package frontier

import (
	"context"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAdmissionFallbackReportsAuthoritativeReason(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	c, err := flow.New(context.Background(), t.Name(), flow.Default(), nil)
	require.NoError(t, err)
	defer c.Close()
	s.SetFlow(c)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "trap/blocked/trap.test", TrapDecision{}) }))
	rows := []discoveryEntry{{key: "a", request: message.FetcherRequest{URI: "http://ready.test/"}}, {key: "b", request: message.FetcherRequest{URI: "http://trap.test/"}}}
	result, err := s.batchAdmissions(context.Background(), rows)
	require.NoError(t, err)
	require.Nil(t, result)
	require.EqualValues(t, 1, c.Snapshot().Counters["publication_admission_fallback_trap"])
	require.EqualValues(t, 2, c.Snapshot().Counters["publication_admission_fallback_records"])
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		_, err := tx.Get([]byte("u/http://ready.test/"))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
}
