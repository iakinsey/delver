package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
	"math"
	"testing"
)

func TestRepeatedSourceBoundedReadAndPurgedGaps(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		if err := write(tx, "repeated/revision", int64(0)); err != nil {
			return err
		}
		if err := tx.Delete([]byte("repeated/projection/00000000000000000001")); err != nil {
			return err
		}
		for i := 0; i < 5; i++ {
			if err := s.enqueueRepeatedProjection(tx, repetition.Update{Epoch: "test"}); err != nil {
				return err
			}
		}
		for i := 1; i <= 2; i++ {
			if err := tx.Delete([]byte(fmt.Sprintf("repeated/projection/%020d", i))); err != nil {
				return err
			}
		}
		return nil
	}))
	rows, through, err := s.ReadRepeatedSource(context.Background(), 0, 2)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.EqualValues(t, 2, through)
	rows, through, err = s.ReadRepeatedSource(context.Background(), through, 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.EqualValues(t, 4, through)
	require.EqualValues(t, 3, rows[0].Revision)
	require.EqualValues(t, 4, rows[1].Revision)
	rows, through, err = s.ReadRepeatedSource(context.Background(), through, 2)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 5, through)
	// Reads do not acknowledge/delete the source or mutate the legacy cursor.
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var projected int64
		require.NoError(t, repeatedRead(tx, "repeated/projected", &projected))
		require.Zero(t, projected)
		var u repetition.Update
		return read(tx, "repeated/projection/00000000000000000003", &u)
	}))
	rows, through, err = s.ReadRepeatedSource(context.Background(), math.MaxInt64, 128)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds source revision")
	require.Empty(t, rows)
	require.EqualValues(t, math.MaxInt64, through)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rows, through, err = s.ReadRepeatedSource(ctx, 2, 2)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, rows)
	require.EqualValues(t, 2, through)
	for _, limit := range []int{0, 129} {
		_, _, err = s.ReadRepeatedSource(context.Background(), 0, limit)
		require.Error(t, err)
	}
}

func TestRepeatedSourceRejectsMismatchedRevision(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		if err := write(tx, "repeated/revision", int64(1)); err != nil {
			return err
		}
		return write(tx, "repeated/projection/00000000000000000001", repetition.Update{Revision: 2})
	}))
	rows, through, err := s.ReadRepeatedSource(context.Background(), 0, 8)
	require.Error(t, err)
	require.Nil(t, rows)
	require.Zero(t, through)
}
