package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
)

func repeatedDump(t *testing.T, s *Store) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("repeated/")); it.ValidForPrefix([]byte("repeated/")); it.Next() {
			key := string(it.Item().KeyCopy(nil))
			value, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			out[key] = string(value)
		}
		return nil
	}))
	return out
}

func TestRepeatedBatchMatchesSingleTransactionsAndReplay(t *testing.T) {
	ctx := context.Background()
	single := repeatedTestStore(t, repetition.Default())
	batched := repeatedTestStore(t, repetition.Default())
	batch := []RepeatedAnalysis{}
	for i := 0; i < 48; i++ {
		c, links := repeatedFixture(fmt.Sprintf("mirror-%d.test", i%3), repeatedBody("shared batch"), i+1)
		if i%4 == 0 {
			c.URI = fmt.Sprintf("http://referrer-%d.test/", i)
		}
		require.NoError(t, single.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 1))
		prepared, err := batched.PrepareRepeatedAnalysis(ctx, string(c.RequestID), c, links)
		require.NoError(t, err)
		batch = append(batch, prepared)
	}
	require.NoError(t, batched.AnalyzeRepeatedBatch(ctx, batch, 1))
	before := repeatedDump(t, batched)
	require.Equal(t, repeatedDump(t, single), before)
	require.NoError(t, batched.AnalyzeRepeatedBatch(ctx, batch, 1))
	require.Equal(t, before, repeatedDump(t, batched))
}

func TestRepeatedBatchLateBlockCancellationAndOwnership(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	batch := []RepeatedAnalysis{}
	for i := 0; i < 3; i++ {
		c, links := repeatedFixture(fmt.Sprintf("site-%d.test", i), repeatedBody("batch"), i+1)
		item, err := s.PrepareRepeatedAnalysis(ctx, string(c.RequestID), c, links)
		require.NoError(t, err)
		batch = append(batch, item)
	}
	before := repeatedDump(t, s)
	_, err = policy.Trigger("http://site-1.test/", "synthetic", "test", "test", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.ErrorIs(t, s.AnalyzeRepeatedBatch(ctx, batch, 1), protection.ErrBlocked)
	require.Equal(t, before, repeatedDump(t, s))
	// The historical reader's fallback retains every unrelated record.
	for i, item := range batch {
		err = s.AnalyzeRepeatedBatch(ctx, []RepeatedAnalysis{item}, 1)
		if i == 1 {
			require.ErrorIs(t, err, protection.ErrBlocked)
		} else {
			require.NoError(t, err)
		}
	}
	view, err := s.RepeatedPages(ctx, "", "", 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, view.Coverage["eligible"])
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.AnalyzeRepeatedBatch(canceled, batch, 1), context.Canceled)
	other := repeatedTestStore(t, repetition.Default())
	require.Error(t, other.AnalyzeRepeatedBatch(ctx, batch, 1))
	require.Error(t, s.AnalyzeRepeatedBatch(ctx, make([]RepeatedAnalysis, 129), 1))
	require.Error(t, s.AnalyzeRepeatedBatch(ctx, []RepeatedAnalysis{{}}, 1))
}

func TestRepeatedBatchSplitsOversizedTransactions(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	require.NoError(t, s.db.Close())
	db, err := badger.Open(badger.DefaultOptions(s.params.Path).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(1024).WithBlockCacheSize(8 << 20))
	require.NoError(t, err)
	s.db = db
	batch := []RepeatedAnalysis{}
	for i := 0; i < 128; i++ {
		c, links := repeatedFixture(fmt.Sprintf("unique-%d.test", i), repeatedBody(fmt.Sprint(i)), i+1)
		item, err := s.PrepareRepeatedAnalysis(ctx, string(c.RequestID), c, links)
		require.NoError(t, err)
		batch = append(batch, item)
	}
	// Establish that the exact unsplit transaction exceeds this database's cap.
	err = s.db.Update(func(tx *badger.Txn) error {
		for _, item := range batch {
			if e := s.observeRepeated(tx, item.profile, item.reason, false, 1); e != nil {
				return e
			}
		}
		return nil
	})
	require.ErrorIs(t, err, badger.ErrTxnTooBig)
	require.NoError(t, s.AnalyzeRepeatedBatch(ctx, batch, 1))
	view, err := s.RepeatedPages(ctx, "", "", 1)
	require.NoError(t, err)
	require.EqualValues(t, 128, view.Coverage["eligible"])
	before := repeatedDump(t, s)
	require.NoError(t, s.AnalyzeRepeatedBatch(ctx, batch, 1))
	require.Equal(t, before, repeatedDump(t, s))
}
