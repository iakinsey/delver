package frontier

import (
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceDebtUsesRevisionProgressIncludingPurgedGaps(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), Retention: DefaultRetention()})
	require.NoError(t, err)
	defer s.Close()
	initial, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, initial["repeated_projection_pending"])
	require.Zero(t, initial["repeated_routing_active"])
	// No outbox rows are needed: removed entries still require the report-side
	// completion barrier to advance through these durable revision positions.
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		if err := write(tx, "repeated/revision", int64(256)); err != nil {
			return err
		}
		if err := write(tx, "repeated/projected", int64(128)); err != nil {
			return err
		}
		return write(tx, "repeated/routing", RepeatedRouting{Phase: "chunks", Target: 12, Completed: 9})
	}))
	pending, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 256, pending["repeated_projection_revision"])
	require.EqualValues(t, 128, pending["repeated_projected_revision"])
	require.EqualValues(t, 128, pending["repeated_projection_pending"])
	require.EqualValues(t, 1, pending["repeated_routing_active"])
	require.EqualValues(t, 12, pending["repeated_routing_target_revision"])
	require.EqualValues(t, 9, pending["repeated_routing_completed_revision"])
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		if err := write(tx, "repeated/projected", int64(256)); err != nil {
			return err
		}
		return write(tx, "repeated/routing", RepeatedRouting{Target: 12, Completed: 12})
	}))
	completed, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, completed["repeated_projection_pending"])
	require.Zero(t, completed["repeated_routing_active"])
	require.EqualValues(t, 12, completed["repeated_routing_completed_revision"])
}
