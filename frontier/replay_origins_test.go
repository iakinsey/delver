package frontier

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestReplayOriginsPreservesEligibilityAndFiltersBeforeExport(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	want := catalogOrigin{ID: 1<<54 + 1, Origin: "https://ready.example.com", Site: "example.com", ReadyAt: 12345, Pending: [4]uint64{1, 2, 3, 4}}
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		if err := write(tx, "mc/origin/"+want.Origin, want); err != nil {
			return err
		}
		return write(tx, "mc/origin/http://blocked.test", catalogOrigin{ID: 2, Origin: "http://blocked.test", Site: "blocked.test"})
	}))
	var output bytes.Buffer
	n, err := s.ReplayOrigins(context.Background(), &output, func(uri string) bool { return strings.Contains(uri, "blocked.test") })
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	var got ReplayOriginRecord
	require.NoError(t, json.Unmarshal(output.Bytes(), &got))
	require.Equal(t, want.ID, got.ID)
	require.Equal(t, want.ReadyAt, got.ReadyAt)
	require.Equal(t, want.Pending, got.Pending)
	require.NotContains(t, output.String(), "blocked.test")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output.Reset()
	_, err = s.ReplayOrigins(ctx, &output, func(string) bool { return false })
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, output.String())
}
