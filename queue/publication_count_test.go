package queue

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/stretchr/testify/require"
)

func TestPublicationCountTracksOnlyCommittedMutations(t *testing.T) {
	p := CrawlQueueParams{Path: t.TempDir(), CrawlID: "committed-count", MaxAttempts: 2}
	q, err := NewCrawlQueue(p)
	require.NoError(t, err)
	s := q.(*crawlQueue)
	defer s.Close()
	controller, err := flow.New(context.Background(), t.Name(), flow.Default(), nil)
	require.NoError(t, err)
	defer controller.Close()
	s.SetOriginAdmission(controller, 2, 16, 32)
	require.NoError(t, s.Prepare())
	check := func(want int64) {
		t.Helper()
		_, raw, err := s.PublicationState()
		require.NoError(t, err)
		require.Equal(t, want, raw)
		counts, err := s.Counts()
		require.NoError(t, err)
		require.Equal(t, counts["pending"]+counts["leased"], raw)
	}
	first, second := crawlRequest(t, "http://first.test/"), crawlRequest(t, "http://second.test/")
	require.NoError(t, s.Put(first, 0))
	require.NoError(t, s.Put(first, 0))
	require.NoError(t, s.Put(second, 0))
	check(2)
	require.NoError(t, s.transaction(func(tx *badger.Txn) error {
		key, err := s.key(first)
		if err != nil {
			return err
		}
		item, err := tx.Get(key)
		if err != nil {
			return err
		}
		var record crawlRecord
		if err := item.Value(func(raw []byte) error { return json.Unmarshal(raw, &record) }); err != nil {
			return err
		}
		record.State = "leased"
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return s.setRecord(tx, key, raw)
	}))
	check(2)
	require.NoError(t, s.EndTransaction(first, true))
	check(1)
	require.NoError(t, s.EndTransaction(second, false))
	check(1)
	require.NoError(t, s.EndTransaction(second, false))
	check(0)
	require.NoError(t, s.Recover("http://second.test/", false))
	check(1)
	require.NoError(t, s.PurgeMatching(context.Background(), func(uri string) bool { return uri == "http://second.test/" }))
	check(0)
	third := crawlRequest(t, "http://third.test/")
	forced := errors.New("synthetic transaction rollback")
	err = s.transaction(func(tx *badger.Txn) error {
		if err := s.putRecord(tx, third); err != nil {
			return err
		}
		return forced
	})
	require.ErrorIs(t, err, forced)
	check(0)
	require.NoError(t, s.Put(third, 0))
	check(1)
	// Capacity reads use the committed scalar and must not wait for the
	// mutation owner. No count is changed until a transaction commits.
	s.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, raw, err := s.PublicationState()
		if err == nil && raw != 1 {
			err = errors.New("wrong committed count")
		}
		done <- err
	}()
	select {
	case err := <-done:
		s.writeMu.Unlock()
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		s.writeMu.Unlock()
		<-done
		t.Fatal("capacity read waited for a queue writer")
	}
	require.NoError(t, s.Close())
	q, err = NewCrawlQueue(p)
	require.NoError(t, err)
	s = q.(*crawlQueue)
	defer s.Close()
	s.SetOriginAdmission(controller, 2, 16, 32)
	require.NoError(t, s.Prepare())
	check(1)
}
