package frontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func publicationRows(t *testing.T, s *Store, n, padding int) []Candidate {
	t.Helper()
	for i := 0; i < n; i++ {
		require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: fmt.Sprintf("http://host-%03d.test/%s", i, strings.Repeat("a", padding))}))
	}
	rows, _, err := s.Pending(context.Background(), "", n)
	require.NoError(t, err)
	require.Len(t, rows, n)
	return rows
}
func TestPublicationBatchCommittedPrefixAndRestart(t *testing.T) {
	ctx := context.Background()
	p := StoreParams{Path: filepath.Join(t.TempDir(), "db"), MaxDispatches: 2}
	s, e := OpenStore(p)
	require.NoError(t, e)
	defer func() { require.NoError(t, s.Close()) }()
	rows := publicationRows(t, s, 4, 0)
	reserved, e := s.ReserveBatch(ctx, rows)
	require.ErrorIs(t, e, ErrDispatchBudget)
	require.Len(t, reserved, 2)
	require.NoError(t, s.Close())
	s, e = OpenStore(p)
	require.NoError(t, e)
	// The committed prefix is replayable with unchanged delivery identities.
	again, e := s.ReserveBatch(ctx, reserved)
	require.NoError(t, e)
	require.Equal(t, reserved, again)
	// Completion can precede the queue-publication acknowledgment.
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: reserved[0].Request, Success: true, HTTPCode: 200}))
	n, e := s.PublishedBatch(ctx, reserved)
	require.NoError(t, e)
	require.Equal(t, 2, n)
	n, e = s.PublishedBatch(ctx, reserved)
	require.NoError(t, e)
	require.Equal(t, 2, n)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["reserved"])
	require.EqualValues(t, 3, counts["pending_and_active"])
}
func TestPublicationBatchCoolingDoesNotReserveSuffix(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir(), OriginDelay: Lifetime(time.Hour)})
	require.NoError(t, e)
	defer s.Close()
	ctx := context.Background()
	rows := publicationRows(t, s, 3, 0)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://host-000.test/other"}))
	same, _, e := s.Pending(ctx, "", 10)
	require.NoError(t, e)
	var other Candidate
	for _, c := range same {
		if strings.HasSuffix(c.Request.URI, "/other") {
			other = c
		}
	}
	prefix, e := s.ReserveBatch(ctx, []Candidate{rows[0], other, rows[2]})
	require.ErrorIs(t, e, ErrCooling)
	require.Len(t, prefix, 1)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 1, counts["reserved"])
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, read(tx, "u/"+rows[2].Request.URI, &c))
		require.Equal(t, "pending", c.State)
		return nil
	}))
}
func TestPublicationBatchSplitsActualOversizedTransactions(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	rows := publicationRows(t, s, 128, 1800)
	require.NoError(t, s.db.Close())
	s.db, e = badger.Open(badger.DefaultOptions(s.params.Path).WithLogger(nil).WithSyncWrites(true).WithMemTableSize(1 << 20).WithValueThreshold(1024).WithBlockCacheSize(8 << 20))
	require.NoError(t, e)
	e = s.db.Update(func(tx *badger.Txn) error {
		for _, c := range rows {
			if e := s.reserveTx(tx, &c); e != nil {
				return e
			}
		}
		return nil
	})
	require.ErrorIs(t, e, badger.ErrTxnTooBig)
	reserved, e := s.ReserveBatch(context.Background(), rows)
	require.NoError(t, e)
	require.Len(t, reserved, 128)
	n, e := s.PublishedBatch(context.Background(), reserved)
	require.NoError(t, e)
	require.Equal(t, 128, n)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["reserved"])
}
func TestPublicationBatchProtectionAndCancellation(t *testing.T) {
	s, e := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, e)
	defer s.Close()
	rows := publicationRows(t, s, 3, 0)
	p, e := protection.Open(filepath.Join(t.TempDir(), "p.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	s.SetProtection(p)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, e := s.ReserveBatch(ctx, rows)
	require.ErrorIs(t, e, context.Canceled)
	require.Empty(t, r)
	reserved, e := s.ReserveBatch(context.Background(), rows)
	require.NoError(t, e)
	_, e = p.Trigger(rows[1].Request.URI, "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	n, e := s.PublishedBatch(context.Background(), reserved)
	require.NoError(t, e)
	require.Equal(t, 3, n)
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		for i, row := range rows {
			var c Candidate
			require.NoError(t, read(tx, "u/"+row.Request.URI, &c))
			if i == 1 {
				require.Equal(t, "reserved", c.State)
			} else {
				require.Equal(t, "dispatched", c.State)
			}
		}
		return nil
	}))
	_, e = s.ReserveBatch(context.Background(), rows)
	require.True(t, errors.Is(e, protection.ErrBlocked))
}
