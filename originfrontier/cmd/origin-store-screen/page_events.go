package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"os"
	"path/filepath"
	"time"
)

func screenPageEvents(ctx context.Context, root string, policy *protection.Policy, pending [][]next.Work) error {
	stores := make([]*next.PageEvents, len(pending))
	for i := range stores {
		path := filepath.Join(root, fmt.Sprintf("events-%d.sqlite", i))
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return errors.New("event screen requires empty stores")
		}
		buckets := []int{}
		for b := 0; b < 4096; b++ {
			if b%len(stores) == i {
				buckets = append(buckets, b)
			}
		}
		store, err := next.OpenPageEvents(ctx, path, fmt.Sprintf("screen-%d", i), buckets, 64/len(stores), policy)
		if err != nil {
			return err
		}
		stores[i] = store
		defer store.Close()
	}
	before := make([]string, len(stores))
	done := make(chan shardResult, len(stores))
	at := time.Now()
	for i, store := range stores {
		go func(i int, store *next.PageEvents) {
			r := shardResult{Shard: i, Rows: len(pending[i])}
			hash := sha256.New()
			start := time.Now()
			samples := []float64{}
			for offset := 0; offset < len(pending[i]); offset += 128 {
				at := time.Now()
				rows := pending[i][offset:min(offset+128, len(pending[i]))]
				e, err := store.Append(ctx, fmt.Sprintf("capture-%d-%d", i, offset), rows)
				if err != nil {
					r.Error = err.Error()
					break
				}
				raw, _ := json.Marshal(e.Work)
				hash.Write(raw)
				samples = append(samples, float64(time.Since(at))/float64(time.Millisecond))
			}
			before[i] = hex.EncodeToString(hash.Sum(nil))
			r.Seconds = time.Since(start).Seconds()
			r.Transactions = dist(samples)
			done <- r
		}(i, store)
	}
	imports := []shardResult{}
	for range stores {
		r := <-done
		if r.Error != "" {
			return errors.New(r.Error)
		}
		imports = append(imports, r)
	}
	elapsed := time.Since(at).Seconds()
	total := 0
	for i, store := range stores {
		var cursor int64
		hash := sha256.New()
		for {
			page, err := store.Read(ctx, cursor)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			for _, event := range page {
				raw, _ := json.Marshal(event.Work)
				hash.Write(raw)
				total += len(event.Work)
				cursor = event.Sequence
			}
		}
		if hex.EncodeToString(hash.Sum(nil)) != before[i] {
			return errors.New("event replay logical hash changed")
		}
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"scope": "admission-only screen; pending event consumer, cleanup, checkpoints and full queue not integrated; NOT live acceptance", "model": "bounded-page-events", "shards": len(stores), "rows": total, "seconds": elapsed, "imports": imports, "logical_hashes": before, "complete": true})
}
