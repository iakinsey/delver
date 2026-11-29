package queue

import (
	"context"
	"encoding/json"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/resource/badgerstore"
	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestContentCompactionPreservesQueueStateAndRemovesSupersededVersions(t *testing.T) {
	root := t.TempDir()
	params := CrawlQueueParams{Path: root + "/queue", CrawlID: "fixture", MaxAttempts: 3}
	created, e := NewCrawlQueue(params)
	require.NoError(t, e)
	q := created.(*crawlQueue)
	request := types.Message{ID: "delivery", MessageType: types.FetcherRequestType, Message: json.RawMessage(`{"uri":"http://fixture.test/","request_id":"delivery"}`)}
	require.NoError(t, q.Put(request, 0))
	key := []byte("outputs\x00fixture\x00http://fixture.test/")
	require.NoError(t, q.db.Update(func(tx *badger.Txn) error {
		return tx.Set(key, []byte(`[{"message_type":3,"message":{"features":{"text":"obsolete synthetic body"}}}]`))
	}))
	require.NoError(t, q.db.Update(func(tx *badger.Txn) error {
		return tx.Set(key, []byte(`[{"message_type":3,"message":{"features":{"title":"Metadata"}}}]`))
	}))
	before, e := badgerstore.Digest(context.Background(), q.db)
	require.NoError(t, e)
	require.NoError(t, q.CompactStoredContent(context.Background()))
	after, e := badgerstore.Digest(context.Background(), q.db)
	require.NoError(t, e)
	require.Equal(t, before, after)
	require.NoError(t, q.db.View(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.AllVersions = true
		it := tx.NewIterator(options)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			require.NoError(t, it.Item().Value(func(value []byte) error { require.NotContains(t, string(value), "obsolete synthetic body"); return nil }))
		}
		return nil
	}))
	require.NoError(t, q.Close())
	reopened, e := NewCrawlQueue(params)
	require.NoError(t, e)
	require.NoError(t, reopened.(interface{ Close() error }).Close())
}
func TestInterruptedReadyContentCompactionRecoversWithoutLosingNewSourceState(t *testing.T) {
	for _, stage := range []string{"ready", "source_renamed", "replacement_installed", "source_advanced"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			params := CrawlQueueParams{Path: root + "/queue", CrawlID: "fixture", MaxAttempts: 3}
			created, e := NewCrawlQueue(params)
			require.NoError(t, e)
			q := created.(*crawlQueue)
			require.NoError(t, q.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("fixture\x00uri"), []byte(`{"fixture":"preserved"}`)) }))
			target := filepath.Join(root, "queue.text-clean-fixture")
			before, after, e := badgerstore.CompactCopy(context.Background(), q.db, target)
			require.NoError(t, e)
			require.Equal(t, before, after)
			if stage == "source_advanced" {
				require.NoError(t, q.db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("fixture\x00new"), []byte(`{"fixture":"new state"}`)) }))
			}
			options := q.db.Opts()
			require.NoError(t, q.Close())
			journal := contentCompaction{Version: 1, Source: params.Path, Replacement: target, Obsolete: target + ".obsolete", Phase: "ready", Digest: before}
			require.NoError(t, writeContentCompaction(journal))
			if stage == "source_renamed" || stage == "replacement_installed" {
				require.NoError(t, os.Rename(params.Path, journal.Obsolete))
			}
			if stage == "replacement_installed" {
				require.NoError(t, os.Rename(target, params.Path))
			}
			require.NoError(t, recoverContentCompaction(params.Path, options))
			db, e := badger.Open(options)
			require.NoError(t, e)
			defer db.Close()
			require.NoError(t, db.View(func(tx *badger.Txn) error {
				_, e := tx.Get([]byte("fixture\x00uri"))
				if e != nil {
					return e
				}
				if stage == "source_advanced" {
					_, e = tx.Get([]byte("fixture\x00new"))
				}
				return e
			}))
		})
	}
}
