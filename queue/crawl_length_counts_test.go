package queue

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestCrawlLengthTracksPendingLeasedAndTerminalStates(t *testing.T) {
	q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "length", MaxAttempts: 2})
	require.NoError(t, err)
	s := q.(*crawlQueue)
	defer s.Close()
	require.NoError(t, s.Prepare())
	first := crawlRequest(t, "http://first.test/")
	second := crawlRequest(t, "http://second.test/")
	require.NoError(t, s.Put(first, 0))
	require.NoError(t, s.Put(second, 0))
	require.EqualValues(t, 2, s.Len())
	for _, state := range []string{"leased", "completed", "failed"} {
		require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
			key, err := s.key(first)
			if err != nil {
				return err
			}
			item, err := tx.Get(key)
			if err != nil {
				return err
			}
			var record crawlRecord
			if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &record) }); err != nil {
				return err
			}
			record.State = state
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			return s.setRecord(tx, key, data)
		}))
		expected := int64(1)
		if state == "leased" {
			expected = 2
		}
		require.Equal(t, expected, s.Len(), state)
	}
	require.NoError(t, s.Close())
	require.EqualValues(t, -1, s.Len())
}

func TestCrawlLengthDoesNotHideDurableCountErrors(t *testing.T) {
	q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "count-error", MaxAttempts: 2})
	require.NoError(t, err)
	s := q.(*crawlQueue)
	defer s.Close()
	require.NoError(t, s.Prepare())
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error {
		return tx.Delete([]byte("count\x00count-error\x00pending"))
	}))
	_, err = s.Counts()
	require.Error(t, err)
	require.EqualValues(t, -1, s.Len(), "unavailable counters were reported as an empty queue")
}
