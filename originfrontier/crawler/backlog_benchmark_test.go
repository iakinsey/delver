package crawler

// Explicit network-free comparison of the real Backlog worker against a
// bounded visited-only subset of current-production staged metadata. This is
// migration-drain capacity, not fetch throughput or live acceptance.
import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type fallbackBacklogTarget struct{ DiscoveryTarget }

func BenchmarkCapturedBacklogHandoff(b *testing.B) {
	root, fixture := os.Getenv("DELVER_NATIVE_BACKLOG_ROOT"), os.Getenv("DELVER_NATIVE_BACKLOG_FIXTURE")
	if b.N != 1 || os.Getenv("DELVER_NATIVE_BACKLOG_MODE") != "isolated-handoff" || !strings.HasPrefix(root, "/var/lib/delver-experiments/") || !strings.HasPrefix(fixture, root+"/") {
		b.Fatal("explicit isolated-handoff mode, private fixture and -benchtime=1x required")
	}
	RegisterNative()
	ctx := context.Background()
	var manifest struct {
		CrawlID string `json:"crawl_id"`
		RunID   string `json:"run_id"`
	}
	raw, err := os.ReadFile(filepath.Join(root, "fixture-manifest.json"))
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		b.Fatal(err)
	}
	var registry struct {
		Crawls map[string]application.CrawlRecord `json:"crawls"`
	}
	raw, err = os.ReadFile(filepath.Join(root, "run-data/workspace/crawls.json"))
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &registry); err != nil {
		b.Fatal(err)
	}
	var run *application.CrawlRun
	for _, candidate := range registry.Crawls[manifest.CrawlID].Runs {
		if candidate.ID == manifest.RunID {
			copy := candidate
			run = &copy
		}
	}
	if run == nil || run.Expert != nil || run.Definition.RetainTextContent {
		b.Fatal("isolated guided run with text retention disabled required")
	}
	runRoot := filepath.Join(root, "run-data/workspace/crawls", manifest.CrawlID, "runs", manifest.RunID)
	app, err := application.CompileOriginCrawl(runRoot, run.ID, run.Definition)
	if err != nil {
		b.Fatal(err)
	}
	policy, err := protection.Open(os.Getenv("DELVER_NATIVE_HISTORY_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	app.Config.HTTPClient.Protection = policy
	ledger, err := report.OpenForMaintenance(app.Config.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		b.Fatal(err)
	}
	defer ledger.Close()
	ledger.SetProtection(policy)
	var params json.RawMessage
	for _, resource := range app.Resources {
		if resource.Type == "origin_frontier" {
			params = resource.Parameters
		}
	}
	resource, err := openNativeResource(ctx, params, application.RuntimeDependencies{Reporter: ledger, Configuration: app.Config})
	if err != nil {
		b.Fatal(err)
	}
	target := resource.(DiscoveryTarget)
	defer resource.(io.Closer).Close()
	capacity := resource.(interface {
		Counts() (map[string]int64, error)
	})
	before, err := capacity.Counts()
	if err != nil {
		b.Fatal(err)
	}
	input, err := os.Open(fixture)
	if err != nil {
		b.Fatal(err)
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	groups := map[string][]message.FetcherRequest{}
	selected := map[byte]int{}
	records := 0
	for scanner.Scan() {
		var row frontier.ReplayStagedRecord
		if err = json.Unmarshal(scanner.Bytes(), &row); err != nil {
			input.Close()
			b.Fatal(err)
		}
		if !strings.HasPrefix(row.Key, "staged/") || len(row.Key) < 8 {
			input.Close()
			b.Fatal("invalid captured key")
		}
		prefix := row.Key[7]
		if selected[prefix] >= 1024 {
			continue
		}
		for _, ref := range []string{row.Request.URI, row.Request.Origin, row.Request.ScopeRoot} {
			if err = policy.Check(ref); err != nil {
				input.Close()
				b.Fatal("derived visited cohort is incompatible with current protection", err)
			}
		}
		selected[prefix]++
		records++
		groups[row.Receipt] = append(groups[row.Receipt], row.Request)
	}
	if err = errors.Join(scanner.Err(), input.Close()); err != nil {
		b.Fatal(err)
	}
	for _, prefix := range []byte{'0', '4', '8', 'c'} {
		if selected[prefix] < 512 {
			b.Fatal("insufficient stratified captured coverage", selected)
		}
	}
	art := filepath.Dir(fixture)
	base := filepath.Join(art, "source-base")
	store, err := frontier.OpenStore(frontier.StoreParams{Path: base})
	if err != nil {
		b.Fatal(err)
	}
	store.SetProtection(policy)
	var keys []string
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err = store.StageDiscovery(ctx, key, groups[key]); err != nil {
			store.Close()
			b.Fatal(err)
		}
	}
	// Equalize the bounded visit hints and verify that this is a visited-only
	// corpus before either timed path runs. This performs no queue admission.
	var warm []message.FetcherRequest
	for _, key := range keys {
		warm = append(warm, groups[key]...)
	}
	if admitted, e := target.Discover(ctx, warm, false); e != nil || admitted != 0 {
		store.Close()
		b.Fatal("visited cohort contains newly eligible work", admitted, e)
	}
	if err = store.Close(); err != nil {
		b.Fatal(err)
	}
	for pair := 0; pair < 5; pair++ {
		order := []bool{false, true}
		if pair%2 != 0 {
			order = []bool{true, false}
		}
		for _, native := range order {
			path := filepath.Join(art, fmt.Sprintf("source-%d-%t", pair, native))
			if err = copyBacklogFixture(base, path); err != nil {
				b.Fatal(err)
			}
			source, err := frontier.OpenMigrationSource(frontier.StoreParams{Path: path})
			if err != nil {
				b.Fatal(err)
			}
			source.SetProtection(policy)
			completed := int64(0)
			capRead := backlogCounts(func() (map[string]int64, error) {
				c, e := capacity.Counts()
				c["pending_and_active"] = max(c["pending_and_active"], int64(2))
				c["completed"] = completed
				return c, e
			})
			destination := target
			if !native {
				destination = fallbackBacklogTarget{target}
			}
			worker := Backlog{Source: source, Target: destination, Capacity: capRead, Limit: 1}
			if _, err = worker.OnMessageContext(ctx, types.Message{}); err != nil {
				source.Close()
				b.Fatal(err)
			}
			completed = 1
			start := time.Now()
			var samples []time.Duration
			for calls := 0; ; calls++ {
				remaining, e := source.DeferredCount(ctx)
				if e != nil {
					source.Close()
					b.Fatal(e)
				}
				if remaining == 0 {
					break
				}
				if calls > records+128 {
					source.Close()
					b.Fatal("handoff stalled or fixture unexpectedly contains new eligible work")
				}
				at := time.Now()
				_, e = worker.OnMessageContext(ctx, types.Message{})
				samples = append(samples, time.Since(at))
				if e != nil {
					source.Close()
					b.Fatal(e)
				}
			}
			elapsed := time.Since(start)
			if err = source.Close(); err != nil {
				b.Fatal(err)
			}
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			percentile := func(p int) time.Duration { return samples[min(len(samples)-1, (len(samples)*p+99)/100-1)] }
			after, e := capacity.Counts()
			if e != nil {
				b.Fatal(e)
			}
			for _, key := range []string{"pending_and_active", "completed", "failed", "purged"} {
				if before[key] != after[key] {
					b.Fatal("visited-only handoff changed native work ownership", key, before[key], after[key])
				}
			}
			b.Logf("pair=%d bounded=%t records=%d passes=%d drain=%s p95=%s p99=%s max=%s native_work_unchanged=true no_network=true excludes_job_poll_cadence=true", pair, native, records, len(samples), elapsed, percentile(95), percentile(99), samples[len(samples)-1])
			if err = os.RemoveAll(path); err != nil {
				b.Fatal(err)
			} // This invocation's private fixture only.
		}
	}
}

func copyBacklogFixture(source, destination string) error {
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == source {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("fixture symlink rejected")
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(output, input)
		if err == nil {
			err = output.Sync()
		}
		return errors.Join(err, output.Close())
	})
}
