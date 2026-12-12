package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// This measures the frontier primitive, not useful pages/sec. Queue, transport,
// extraction and reporting ceilings must be measured in the application run.
func BenchmarkCapturedFrontierCycle(b *testing.B) {
	root, input := os.Getenv("DELVER_FRONTIERLAB_ROOT"), os.Getenv("DELVER_FRONTIERLAB_INPUT")
	if root == "" || input == "" {
		b.Fatal("DELVER_FRONTIERLAB_ROOT and DELVER_FRONTIERLAB_INPUT are required")
	}
	store, err := Open(root)
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	f, err := os.Open(input)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	groups := make([][]Pending, len(store.shards))
	selected := 0
	origins := map[string]bool{}
	spread := os.Getenv("DELVER_FRONTIERLAB_COHORT") == "origins"
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		row, e := ProjectPrimary(scan.Bytes())
		if e != nil {
			b.Fatal(e)
		}
		if !row.Queued || spread && origins[row.Origin] {
			continue
		}
		origins[row.Origin] = true
		owner, e := store.manifest.RouteCanonicalSite(row.Site)
		if e != nil {
			b.Fatal(e)
		}

		groups[owner.Shard] = append(groups[owner.Shard], row)
		selected++
		if selected == 128 {
			break
		}

	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	var active []int
	for i, g := range groups {
		if len(g) > 0 {
			active = append(active, i)
		}
	}
	if len(active) == 0 {
		b.Fatal("captured fixture has no runnable pending cohort")
	}
	variants := make([][2][]Pending, len(groups))
	steps := make([]uint64, len(groups))
	for shard, rows := range groups {
		for variant, reason := range []string{"connection", "timeout"} {
			for _, row := range rows {
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(row.Payload, &payload); err != nil {
					b.Fatal(err)
				}
				payload["last_failure"], _ = json.Marshal(reason)
				row.Payload, err = json.Marshal(payload)
				if err != nil {
					b.Fatal(err)
				}
				variants[shard][variant] = append(variants[shard][variant], row)
			}
		}
	}
	ctx := context.Background()
	b.SetParallelism(8)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {

			var wait sync.WaitGroup
			failures := make(chan error, len(active))
			for _, shard := range active {
				wait.Add(1)
				go func(shard int) {
					defer wait.Done()
					owner := store.manifest.Owners[shard]
					rows := groups[shard]
					strategy := "b"
					if rows[0].Class >= 2 {
						strategy = "t"
					}
					err := store.WithOwner(owner, func(e Engine) error {
						rows = variants[shard][steps[shard]%2]
						steps[shard]++
						if sqlite, ok := e.(*SQLite); ok {
							heads, err := sqlite.Heads(ctx, rows[0].Class, strategy, 1<<62, 1, func(string) bool { return true })
							if err != nil {
								return err
							}
							if len(heads) > 0 {
								if _, err = sqlite.LoadNormalized(ctx, heads[0].ID); err != nil {
									return err
								}
							}
							return sqlite.ApplyNormalized(ctx, rows)
						}
						model := HotCold{e}
						heads, _, err := model.HeadPage(ctx, rows[0].Class, strategy, nil, func(string) bool { return true }, 1)
						if err != nil {
							return err
						}
						if len(heads) > 0 {
							if _, err = model.Load(ctx, heads[0].ID); err != nil {
								return err
							}
						}
						return model.Apply(ctx, rows)
					})

					failures <- err
				}(shard)
			}
			wait.Wait()
			close(failures)
			for err := range failures {
				if err != nil {
					b.Error(err)
					return
				}
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(selected), "records/cycle")
	b.ReportMetric(float64(len(active)), "active_shards")
	b.ReportMetric(float64(len(groups)), "physical_shards")
	if out := os.Getenv("DELVER_FRONTIERLAB_MEASUREMENT"); out != "" {
		if !filepath.IsAbs(out) {
			b.Fatal("measurement output must be an absolute private artifact path")
		}
		file, err := os.OpenFile(filepath.Clean(out), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			b.Fatal(err)
		}
		err = json.NewEncoder(file).Encode(map[string]interface{}{"scope": "frontier primitive only", "engine": store.manifest.Engine, "physical_shards": len(groups), "active_shards": len(active), "iterations": b.N, "source_sha256": store.manifest.SourceSHA256})
		if e := file.Close(); err == nil {
			err = e
		}
		if err != nil {
			b.Fatal(err)
		}
	}
}
