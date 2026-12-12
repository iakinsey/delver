package queue

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func BenchmarkCrawlLengthAfterTerminalHistory(b *testing.B) {
	b.StopTimer()
	q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(b.TempDir(), "queue"), CrawlID: "length-bench", MaxAttempts: 2})
	if err != nil {
		b.Fatal(err)
	}
	s := q.(*crawlQueue)
	defer s.Close()
	if err := s.Prepare(); err != nil {
		b.Fatal(err)
	}
	for _, state := range []string{"pending", "completed"} {
		for start := 0; start < 50000; start += 128 {
			err := s.db.Update(func(tx *badger.Txn) error {
				for i := start; i < min(start+128, 50000); i++ {
					uri := fmt.Sprintf("http://history-%06d.test/page", i)
					body, err := json.Marshal(message.FetcherRequest{URI: uri})
					if err != nil {
						return err
					}
					record := crawlRecord{Message: types.Message{ID: fmt.Sprint(i), MessageType: types.FetcherRequestType, Message: body}, State: state}
					data, err := json.Marshal(record)
					if err != nil {
						return err
					}
					if err := s.setRecord(tx, []byte("length-bench\x00"+uri), data); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	}
	body, err := json.Marshal(message.FetcherRequest{URI: "http://ready.test/page"})
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Put(types.Message{ID: "ready", MessageType: types.FetcherRequestType, Message: body}, 0); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		if got := s.Len(); got != 1 {
			b.Fatalf("length=%d, want 1", got)
		}
	}
	b.StopTimer()
}
