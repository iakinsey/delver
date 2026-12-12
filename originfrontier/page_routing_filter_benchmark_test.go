package originfrontier

// This explicit, network-free component comparison uses an existing protected
// native clone and captured discoveries. It does not measure crawler throughput.
import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
)

func BenchmarkCapturedRoutingGroupFilter(b *testing.B) {
	root, fixture := os.Getenv("DELVER_NATIVE_FILTER_ROOT"), os.Getenv("DELVER_NATIVE_FILTER_FIXTURE")
	if b.N != 1 || os.Getenv("DELVER_NATIVE_FILTER_MODE") != "isolated-filter" || !strings.HasPrefix(root, "/var/lib/delver-experiments/") || !strings.HasPrefix(fixture, "/var/lib/delver-experiments/") {
		b.Fatal("explicit isolated-filter mode, private native root/fixture and -benchtime=1x required")
	}
	policy, err := protection.Open(os.Getenv("DELVER_NATIVE_HISTORY_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	layout, err := ReadLayout(filepath.Join(root, "ownership.json"))
	if err != nil {
		b.Fatal(err)
	}
	q, err := OpenSpineQueue(context.Background(), root, ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 4096, HistoryBytes: 64 << 20, NativeURLAccounting: true, Policy: policy}, len(layout.Shards))
	if err != nil {
		b.Fatal(err)
	}
	defer q.Close()
	ledger, err := report.OpenForMaintenance(os.Getenv("DELVER_NATIVE_FILTER_REPORT"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer ledger.Close()
	if err = q.BindReportProjection(ledger); err != nil {
		b.Fatal(err)
	}
	before, err := q.Counts()
	if err != nil {
		b.Fatal(err)
	}
	file, err := os.Open(fixture)
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	groups := make([][]Work, len(layout.Shards))
	records := 0
	for scan.Scan() {
		var row frontier.ReplayStagedRecord
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		put, allowed, e := q.preparePageDiscovery(context.Background(), row.Request, types.Message{})
		if e != nil {
			b.Fatal(e)
		}
		if !allowed {
			continue
		}
		node := q.ownerIndex(put.work.Site)
		if len(groups[node]) < 128 {
			groups[node] = append(groups[node], put.work)
			records++
		}
		if records == 128*len(groups) {
			break
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if records < 128 {
		b.Fatal("insufficient captured observations")
	}
	run := func(parts int, grouped bool) []Work {
		var outputs []Work
		for node, work := range groups {
			if len(work) == 0 {
				continue
			}
			var inputs []NativeEffects
			size := (len(work) + parts - 1) / parts
			for offset := 0; offset < len(work); offset += size {
				inputs = append(inputs, NativeEffects{Identity: fmt.Sprint(offset), Work: work[offset:min(offset+size, len(work))]})
			}
			if grouped {
				got, e := q.filterRoutedInputs(context.Background(), node, inputs)
				if e != nil {
					b.Fatal(e)
				}
				for _, input := range got {
					outputs = append(outputs, input.Work...)
				}
			} else {
				for _, input := range inputs {
					puts := make([]readyCommand, len(input.Work))
					for i, w := range input.Work {
						puts[i] = readyCommand{work: w}
					}
					answer := q.filterPageDiscoveries(context.Background(), node, puts)
					if answer.err != nil {
						b.Fatal(answer.err)
					}
					input.Work = nil
					for _, put := range answer.puts {
						input.Work = append(input.Work, put.work)
					}
					outputs = append(outputs, input.Work...)
				}
			}
		}
		return outputs
	}
	for _, parts := range []int{1, 4, 16} {
		var expected []Work
		for warm := 0; warm < 5; warm++ {
			expected = run(parts, false)
		}
		for pair := 0; pair < 5; pair++ {
			for _, mode := range []string{"per-part", "grouped", "unchanged-control"} {
				var beforeMemory, afterMemory runtime.MemStats
				runtime.ReadMemStats(&beforeMemory)
				var times []int64
				var total int64
				for repeat := 0; repeat < 100; repeat++ {
					started := time.Now()
					outputs := run(parts, mode == "grouped")
					ns := time.Since(started).Nanoseconds()
					total += ns
					times = append(times, ns)
					if !reflect.DeepEqual(expected, outputs) {
						b.Fatal("filter grouping changed discoveries")
					}
				}
				runtime.ReadMemStats(&afterMemory)
				sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
				raw, _ := json.Marshal(map[string]interface{}{"parts": parts, "pair": pair, "mode": mode, "records": records, "repetitions": 100, "nanoseconds": total, "p95_ns": times[94], "p99_ns": times[98], "allocated_bytes": afterMemory.TotalAlloc - beforeMemory.TotalAlloc, "allocations": afterMemory.Mallocs - beforeMemory.Mallocs})
				fmt.Println("FILTER_MEASUREMENT " + string(raw))
			}
		}
	}
	after, err := q.Counts()
	if err != nil {
		b.Fatal(err)
	}
	for _, key := range []string{"pending_and_active", "completed", "failed", "purged", "routing_pending"} {
		if before[key] != after[key] {
			b.Fatal("component comparison mutated durable native counts", key, before[key], after[key])
		}
	}
}
