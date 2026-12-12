package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Actual captured state-neutral deliveries, complete durable staging and drain
// lifecycle. This is an ownership-processing kernel, not an HTML/RPS result.
// Invoke with -benchtime=64x and the closed isolated captured workspace.
func BenchmarkCapturedNeutralDiscoveryLifecycle(b *testing.B) {
	b.StopTimer()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(os.Getenv("DELVER_FRONTIERLAB_WORKSPACE"))
	if err != nil || !strings.HasPrefix(root, "/var/lib/delver-experiments/") {
		b.Fatal("closed isolated workspace required", err)
	}
	run := filepath.Join(root, "crawls", "2cd2d7a7-def3-4703-b788-f7d72b3f99d5", "runs", "a42f4bb6-a8a5-43ef-b99e-55f025234699")
	var params frontier.StoreParams
	raw, err := os.ReadFile(os.Getenv("DELVER_FRONTIERLAB_PARAMETERS"))
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &params); err != nil {
		b.Fatal(err)
	}
	params.Path = filepath.Join(run, "frontier")
	params.CacheBudgetMB = 32
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	metadata, err := frontier.OpenStore(params)
	if err != nil {
		b.Fatal(err)
	}
	defer metadata.Close()
	metadata.SetProtection(policy)
	l, err := Open(params.Path + ".shards")
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableConcurrentEvidence(); err != nil {
		b.Fatal(err)
	}
	s, err := NewNativeDetectorWorkerStore(ctx, l, params, policy, metadata)
	if err != nil {
		b.Fatal(err)
	}
	chunks := loadCapturedStaged(b)
	// Choose across four disjoint captured hash ranges rather than one prefix.
	groups := map[byte][]capturedStagedChunk{}
	for _, chunk := range chunks {
		if len(chunk.Events) == 0 {
			continue
		}
		var keep []StagedEvent
		for _, event := range chunk.Events {
			_, record, found, err := s.lookup(ctx, event.Request.URI)
			if err != nil {
				b.Fatal(err)
			}
			if !found || !record.Candidate.NormalPinned || record.Candidate.Repeated || record.TrapExcluded || record.Candidate.State == "excluded" {
				continue
			}
			r := event.Request
			if util.URLFileExcluded(r.URI, s.params.ExcludedExtensions) {
				continue
			}
			c := record.Candidate
			if r.BetterTraversalThan(c.Request) && c.State != "dedup" && c.State != "failed" {
				continue
			}
			if r.Attempt != 0 || r.RequestID != "" || r.FrontierGeneration != "" || r.QueuedAt != 0 || r.Host != "" || r.Protocol != "" {
				continue
			}
			blocked, err := s.evidenceTrapExcluded(ctx, r.URI)
			if err != nil {
				b.Fatal(err)
			}
			if blocked {
				continue
			}
			clean := true
			for _, ref := range []string{r.URI, r.Origin, r.ScopeRoot, c.Request.Origin, c.Request.ScopeRoot} {
				if ref != "" && policy.Check(ref) != nil {
					clean = false
				}
			}
			if clean {
				keep = append(keep, event)
			}
		}
		if len(keep) > 0 {
			chunk.Events = keep
			prefix := chunk.Receipt[len("discovery/")]
			groups[prefix] = append(groups[prefix], chunk)
		}
	}
	var chosen []capturedStagedChunk
	for i := 0; len(chosen) < b.N; i++ {
		progress := false
		for _, prefix := range []byte{'0', '4', '8', 'c'} {
			if i < len(groups[prefix]) {
				chosen = append(chosen, groups[prefix][i])
				progress = true
				if len(chosen) == b.N {
					break
				}
			}
		}
		if !progress {
			b.Fatal("insufficient distinct captured neutral chunks", len(chosen), b.N)
		}
	}
	// Hash every affected existing candidate before and after. New reference-only
	// aliases are permitted; scheduling/provenance state must remain identical.
	before := map[string][32]byte{}
	for _, chunk := range chosen {
		for _, event := range chunk.Events {
			_, row, found, err := s.lookup(ctx, event.Request.URI)
			if err != nil || !found {
				b.Fatal(err)
			}
			data, err := json.Marshal(row)
			if err != nil {
				b.Fatal(err)
			}
			before[event.Request.URI] = sha256.Sum256(data)
		}
	}
	initial, err := s.Counts()
	if err != nil || initial["deferred_discoveries"] != 0 {
		b.Fatal("empty initial staging fixture required", initial, err)
	}
	stagedOnly := os.Getenv("DELVER_FRONTIERLAB_PRESTAGED") == "1"
	total := 0
	if stagedOnly {
		for i, chunk := range chosen {
			id := fmt.Sprintf("pre-staged-kernel/%s/%d", chunk.Receipt, i)
			fence := func(rows []message.FetcherRequest, commit func() error) error {
				var refs []string
				for _, r := range rows {
					refs = append(refs, r.URI, r.Origin, r.ScopeRoot)
				}
				return policy.GuardMany(refs, commit)
			}
			deliverySite := site.Key(chunk.Events[0].Request.Origin)
			if deliverySite == "" {
				deliverySite = site.Key(chunk.Events[0].Request.URI)
			}
			if _, err = l.StageChunk(ctx, id, deliverySite, chunk.Events, fence); err != nil {
				b.Fatal(err)
			}
			total += len(chunk.Events)
		}
	}
	cpu := capturedFamilyCPU(b)
	start := time.Now()
	b.ResetTimer()
	b.StartTimer()
	for i, chunk := range chosen {
		if stagedOnly {
			break
		}
		requests := make([]message.FetcherRequest, len(chunk.Events))
		for j, event := range chunk.Events {
			requests[j] = event.Request
		}
		id := fmt.Sprintf("neutral-kernel/%s/%d", chunk.Receipt, i)
		if err = s.StageDiscovery(ctx, id, requests); err != nil {
			b.Fatal(err)
		}
		total += len(requests)
	}
	for pass := 0; ; pass++ {
		counts, err := s.Counts()
		if err != nil {
			b.Fatal(err)
		}
		if counts["deferred_discoveries"] == 0 {
			break
		}
		if pass > 4*b.N+32 {
			b.Fatal("neutral discoveries did not drain", counts)
		}
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	elapsed := time.Since(start)
	usedCPU := capturedFamilyCPU(b) - cpu
	for uri, want := range before {
		_, row, found, err := s.lookup(ctx, uri)
		if err != nil || !found {
			b.Fatal(err)
		}
		data, err := json.Marshal(row)
		if err != nil || sha256.Sum256(data) != want {
			b.Fatal("neutral lifecycle changed retained state", err)
		}
	}
	b.ReportMetric(float64(total)/elapsed.Seconds(), "completed_events/s")
	b.ReportMetric(usedCPU*1000/float64(total), "cpu_ms/event")
	b.ReportMetric(float64(total)/float64(b.N), "events/chunk")
	b.ReportAllocs()
}
