package queue

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
)

// This measures the ordinary queue interface, including durable output receipts
// and acknowledgments. It is a queue kernel benchmark, not crawler throughput.
func BenchmarkConcurrentFileQueuePipeline(b *testing.B) {
	for _, producers := range []int{1, 8, 24} {
		b.Run(fmt.Sprint(producers), func(b *testing.B) {
			root := b.TempDir()
			q := NewFileQueue(FileQueueParams{Name: "pipeline", Path: root + "/pending", DlqPath: root + "/failed", MaxAttempts: 3, MaxPollDelayMs: 20}).(*fileQueue)
			payload, err := json.Marshal(map[string]string{"uri": "http://fixture.invalid/", "synthetic_metadata": strings.Repeat("0123456789abcdef", 4096)})
			if err != nil {
				b.Fatal(err)
			}
			if err = q.Start(); err != nil {
				b.Fatal(err)
			}
			defer q.Stop()
			var next atomic.Int64
			errors := make(chan error, producers+1)
			var writers sync.WaitGroup
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < producers; i++ {
				writers.Add(1)
				go func() {
					defer writers.Done()
					for {
						n := next.Add(1)
						if n > int64(b.N) {
							return
						}
						if err := q.Put(types.Message{Message: payload}, 0); err != nil {
							errors <- err
							return
						}
					}
				}()
			}
			for i := 0; i < b.N; i++ {
				select {
				case m := <-q.GetChannel():
					if err := q.SaveOutputs(m, []types.Message{{ID: "output-" + m.ID, Message: json.RawMessage(`{"fixture":true}`)}}); err != nil {
						b.Fatal(err)
					}
					if err := q.EndTransaction(m, true); err != nil {
						b.Fatal(err)
					}
				case err := <-errors:
					b.Fatal(err)
				case <-time.After(30 * time.Second):
					b.Fatal("queue pipeline stalled")
				}
			}
			writers.Wait()
			b.StopTimer()
			if q.Len() != 0 {
				b.Fatal("outstanding queue records")
			}
		})
	}
}
