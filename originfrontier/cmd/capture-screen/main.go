// Read-only scheduling screen of protected captured metadata. This has no
// networking and is not a full crawler performance or acceptance benchmark.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"hash/fnv"
	"io"
	"os"
	"runtime"
	"sort"
	"time"
)

type row struct {
	ID      uint64 `json:"id"`
	URL     string `json:"uri"`
	Origin  string `json:"origin"`
	Site    string `json:"site"`
	Class   int    `json:"class"`
	Payload struct {
		Request struct {
			Depth, Hops int
			Source      string `json:"origin"`
			Scope       string `json:"scope_root"`
		}
	} `json:"payload"`
}

func scan(path, expected string, visit func([]byte) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(file, hash))
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		if err = visit(scanner.Bytes()); err != nil {
			return err
		}
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		return fmt.Errorf("capture checksum mismatch")
	}
	return nil
}
func run() error {
	owners := flag.String("owners", "", "protected active-owner capture")
	records := flag.String("records", "", "protected metadata capture")
	ownerHash := flag.String("owners-sha256", "", "expected active-owner SHA256")
	recordHash := flag.String("records-sha256", "", "expected metadata SHA256")
	shards := flag.Int("shards", 4, "physical owners: 1,2,4,8")
	flag.Parse()
	if *shards != 1 && *shards != 2 && *shards != 4 && *shards != 8 {
		return fmt.Errorf("unsupported shard count")
	}
	if len(*ownerHash) != 64 || len(*recordHash) != 64 {
		return fmt.Errorf("verified capture hashes required")
	}
	active := map[uint64]bool{}
	if err := scan(*owners, *ownerHash, func(raw []byte) error {
		var owner struct{ Row row }
		if err := json.Unmarshal(raw, &owner); err != nil {
			return err
		}
		if owner.Row.ID == 0 || active[owner.Row.ID] {
			return fmt.Errorf("duplicate/zero active identity")
		}
		active[owner.Row.ID] = true
		return nil
	}); err != nil {
		return err
	}
	cores := make([]*next.Core, *shards)
	for i := range cores {
		cores[i] = next.NewCore()
	}
	credits := make([]map[string]int, *shards)
	for i := range credits {
		credits[i] = map[string]int{}
	}
	count, scanned := 0, 0
	started := time.Now()
	if err := scan(*records, *recordHash, func(raw []byte) error {
		var header struct {
			ID uint64 `json:"id"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return err
		}
		scanned++
		if !active[header.ID] {
			return nil
		}
		var r row
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		h := fnv.New64a()
		h.Write([]byte(r.Site))
		owner := int(h.Sum64() % uint64(*shards))
		added, err := cores[owner].Add(next.Work{ID: r.ID, URL: r.URL, Origin: r.Origin, Site: r.Site, Source: r.Payload.Request.Source, Scope: r.Payload.Request.Scope, Depth: r.Payload.Request.Depth, Hops: r.Payload.Request.Hops, Repeated: r.Class != 0})
		if err != nil {
			return err
		}
		if !added {
			return fmt.Errorf("duplicate active URL")
		}
		credits[owner][r.Origin] = 2
		count++
		return nil
	}); err != nil {
		return err
	}
	if count != len(active) {
		return fmt.Errorf("incomplete active capture: loaded=%d expected=%d", count, len(active))
	}
	load := time.Since(started)
	active = nil
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	type distribution struct {
		Count              int
		P50, P95, P99, Max float64
	}
	latencies := map[next.Strategy]distribution{}
	for _, strategy := range []next.Strategy{next.BreadthFirst, next.DepthFirst, next.HostDiverse, next.Adaptive} {
		var samples []float64
		for repeat := 0; repeat < 100; repeat++ {
			start := time.Now()
			for shard, c := range cores {
				if _, err := c.Window(strategy, 32, credits[shard]); err != nil {
					return err
				}
			}
			samples = append(samples, float64(time.Since(start))/float64(time.Millisecond))
		}
		sort.Float64s(samples)
		latencies[strategy] = distribution{len(samples), samples[49], samples[94], samples[98], samples[99]}
	}
	origins := 0
	for _, c := range credits {
		origins += len(c)
	}
	result := map[string]interface{}{"scope": "resident scheduling kernel only; no network, worker pipeline or acceptance claim", "active_records": count, "scanned_records": scanned, "active_origins": origins, "shards": *shards, "load_seconds": load.Seconds(), "live_heap_bytes": memory.HeapAlloc, "heap_system_bytes": memory.HeapSys, "selection_ms": latencies, "retained_history_loaded_into_core": 0}
	return json.NewEncoder(os.Stdout).Encode(result)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
