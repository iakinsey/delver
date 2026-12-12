package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type replayQueueRecord struct {
	Message types.Message
	State   string
}

func InspectReplayDeliveries(path, crawl string, requests []message.FetcherRequest) (map[string]int, error) {
	if len(requests) > 1024 {
		return nil, fmt.Errorf("replay ownership inspection exceeds bound")
	}
	rows, err := readReplayDeliveries(path, crawl, requests)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.State]++
	}
	return counts, nil
}

func readReplayDeliveries(path, crawl string, requests []message.FetcherRequest) (map[string]replayQueueRecord, error) {
	db, err := badger.Open(badger.DefaultOptions(path).WithLogger(nil).WithReadOnly(true).WithBlockCacheSize(16 << 20).WithIndexCacheSize(8 << 20))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	result := map[string]replayQueueRecord{}
	err = db.View(func(tx *badger.Txn) error {
		for _, request := range requests {
			item, err := tx.Get([]byte(crawl + "\x00" + request.URI))
			if err != nil {
				return err
			}
			var record replayQueueRecord
			if err = item.Value(func(b []byte) error { return json.Unmarshal(b, &record) }); err != nil {
				return err
			}
			var queued message.FetcherRequest
			if err = json.Unmarshal(record.Message.Message, &queued); err != nil {
				return err
			}
			if queued.URI != request.URI || queued.FrontierGeneration != request.FrontierGeneration {
				return fmt.Errorf("captured queue/frontier generation mismatch")
			}
			result[request.URI] = record
		}
		return nil
	})
	return result, err
}

// RecoverIsolatedDeliveries explicitly refetches outstanding clone deliveries
// whose post-fetch envelopes/objects were deliberately not captured. It uses
// ordinary queue completion/recovery, not a replacement queue implementation.
// Both captured source paths must differ from the isolated destinations.
func RecoverIsolatedDeliveries(ctx context.Context, targetFrontier, targetQueue string, fp frontier.StoreParams, qp queue.CrawlQueueParams, policy *protection.Policy, requests []message.FetcherRequest, bindings ...ReplayDeliveryStore) (int, error) {
	if len(requests) > 1024 || len(bindings) > 1 {
		return 0, fmt.Errorf("clone recovery exceeds delivery or binding bounds")
	}
	for _, pair := range [][2]string{{fp.Path, targetFrontier}, {qp.Path, targetQueue}} {
		a, e := filepath.Abs(pair[0])
		if e != nil {
			return 0, e
		}
		b, e := filepath.Abs(pair[1])
		if e != nil {
			return 0, e
		}
		if a == b {
			return 0, fmt.Errorf("refusing source resource mutation")
		}
	}
	if policy == nil {
		return 0, fmt.Errorf("captured protection required")
	}
	for _, r := range requests {
		if err := policy.Check(r.URI); err != nil {
			return 0, err
		}
	}
	records, err := readReplayDeliveries(targetQueue, qp.CrawlID, requests)
	if err != nil {
		return 0, err
	}
	var store ReplayDeliveryStore
	if len(bindings) == 1 {
		store = bindings[0]
		if store == nil {
			return 0, fmt.Errorf("nil replay frontier binding")
		}
		actual, err := filepath.Abs(store.ReplayStoragePath())
		if err != nil {
			return 0, err
		}
		expected, err := filepath.Abs(targetFrontier)
		if err != nil {
			return 0, err
		}
		if actual != expected {
			return 0, fmt.Errorf("replay binding does not own isolated target")
		}
	} else {
		fp.Path = targetFrontier
		legacy, err := frontier.OpenStore(fp)
		if err != nil {
			return 0, err
		}
		defer legacy.Close()
		legacy.SetProtection(policy)
		store = legacyReplayBinding{legacy, targetFrontier}
	}
	qp.Path = targetQueue
	q, err := queue.NewCrawlQueue(qp)
	if err != nil {
		return 0, err
	}
	native := q.(interface {
		Close() error
		EndTransaction(types.Message, bool) error
		Recover(string, bool) error
		SetProtection(*protection.Policy)
	})
	native.SetProtection(policy)
	for _, r := range requests {
		current, found, e := store.DispatchedRequest(r.URI)
		if e != nil {
			err = e
			break
		}
		if !found || current.FrontierGeneration != r.FrontierGeneration {
			err = fmt.Errorf("captured dispatched frontier identity changed")
			break
		}
		record := records[r.URI]
		var queued message.FetcherRequest
		if err = json.Unmarshal(record.Message.Message, &queued); err != nil {
			break
		}
		// A pending replacement is the durable recovery receipt after a crash.
		if queued.RequestID != r.RequestID && record.State == "pending" {
			continue
		}
		if err = ctx.Err(); err != nil {
			break
		}
		if err = native.EndTransaction(record.Message, true); err != nil {
			break
		}
		if err = native.Recover(r.URI, true); err != nil {
			break
		}
	}
	if ce := native.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return 0, err
	}
	records, err = readReplayDeliveries(targetQueue, qp.CrawlID, requests)
	if err != nil {
		return 0, err
	}
	for i, r := range requests {
		var queued message.FetcherRequest
		if err = json.Unmarshal(records[r.URI].Message.Message, &queued); err != nil {
			return i, err
		}
		if records[r.URI].State != "pending" {
			return i, fmt.Errorf("recovered clone queue entry is not pending")
		}
		if err = store.RebindReplayDelivery(ctx, r.URI, r.RequestID, r.FrontierGeneration, queued.RequestID); err != nil {
			return i, err
		}
	}
	return len(requests), nil
}

// ReplayDeliveryStore is an offline recovery-tool capability, not a new queue or
// worker contract. Its path binds recovery to the independently isolated target.
type ReplayDeliveryStore interface {
	ReplayStoragePath() string
	DispatchedRequest(string) (message.FetcherRequest, bool, error)
	RebindReplayDelivery(context.Context, string, types.UUID, types.UUID, types.UUID) error
}
type legacyReplayBinding struct {
	*frontier.Store
	path string
}

func (s legacyReplayBinding) ReplayStoragePath() string { return s.path }
