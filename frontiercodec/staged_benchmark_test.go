package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

type capturedStagedChunk struct {
	Receipt string
	Events  []StagedEvent
}

func loadCapturedStaged(b *testing.B) []capturedStagedChunk {
	b.Helper()
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_STAGED"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var chunks []capturedStagedChunk
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	ref := func(raw string, id int64) IdentityRef {
		if raw == "" {
			return IdentityRef{}
		}
		index := strings.Index(raw[strings.Index(raw, "://")+3:], "/") + strings.Index(raw, "://") + 3
		if index < 3 {
			b.Fatal("invalid captured reference")
		}
		return IdentityRef{id, raw, raw[:index], site.Key(raw)}
	}
	for scan.Scan() {
		var row struct {
			Key, Receipt, Canonical, Site, HTTPOrigin string
			ID                                        int64
			SourceURLID                               int64 `json:"source_url_id"`
			ScopeURLID                                int64 `json:"scope_url_id"`
			SourceEvidenceID                          int64 `json:"source_evidence_id"`
			SourceRepeated                            bool  `json:"source_repeated"`
			Request                                   message.FetcherRequest
		}
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		parts := strings.Split(row.Key, "/")
		if len(parts) != 3 {
			b.Fatal("invalid captured delivery position")
		}
		position, err := strconv.Atoi(parts[2])
		if err != nil {
			b.Fatal(err)
		}
		if len(chunks) == 0 || chunks[len(chunks)-1].Receipt != row.Receipt {
			chunks = append(chunks, capturedStagedChunk{Receipt: row.Receipt})
		}
		i := len(chunks) - 1
		chunks[i].Events = append(chunks[i].Events, StagedEvent{uint8(position % 128), ref(row.Canonical, row.ID), ref(row.Request.Origin, row.SourceURLID), ref(row.Request.ScopeRoot, row.ScopeURLID), row.SourceEvidenceID, row.SourceRepeated, row.Request})
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if len(chunks) == 0 {
		b.Fatal("empty captured staging cohort")
	}
	return chunks
}

// This is a representation/receipt screen, NOT application admission or HTML
// throughput. It deliberately stages every input without early known-URL
// coalescing, so it may not be compared to the live complete StageDiscovery path.
func BenchmarkCapturedStageRepresentation(b *testing.B) {
	chunks := loadCapturedStaged(b)
	if b.N > len(chunks) {
		b.Fatal("use a fixed iteration count within captured chunk count")
	}
	engine := os.Getenv("DELVER_FRONTIERLAB_ENGINE")
	m, err := NewManifest(engine, strings.Repeat("a", 64), 4, 64<<20)
	if err != nil {
		b.Fatal(err)
	}
	l, err := Create(filepath.Join(b.TempDir(), "db"), m)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	ctx := context.Background()
	wanted := map[int64]bool{}
	for _, chunk := range chunks[:b.N] {
		for _, event := range chunk.Events {
			for _, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
				if ref.ID > 0 {
					wanted[ref.ID] = true
				}
			}
		}
	}
	// Seed ALL known references before assigning IDs for genuinely unknown URLs.
	// The earlier 200k screen omitted most targets and is unsuitable here.
	primary, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_INPUT"))
	if err != nil {
		b.Fatal(err)
	}
	defer primary.Close()
	scan := bufio.NewScanner(primary)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	var refs []IdentityRef
	flush := func() {
		if len(refs) == 0 {
			return
		}
		if _, err := l.InternReferences(ctx, refs); err != nil {
			b.Fatal(err)
		}
		refs = refs[:0]
	}
	for scan.Scan() {
		var identity struct{ ID int64 }
		if err = json.Unmarshal(scan.Bytes(), &identity); err != nil {
			b.Fatal(err)
		}
		if !wanted[identity.ID] {
			continue
		}
		row, err := ProjectPrimary(scan.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		refs = append(refs, IdentityRef{row.ID, row.URI, row.Origin, row.Site})
		delete(wanted, row.ID)
		if len(refs) == 128 {
			flush()
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	flush()
	if len(wanted) > 0 {
		b.Fatal("captured primary projection omits known references", len(wanted))
	}
	latencies := make([]int64, b.N)
	total := 0
	cpuStarted := capturedFamilyCPU(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		if _, err = l.StageChunk(ctx, chunks[i].Receipt, chunks[i].Events[0].Source.Site, chunks[i].Events, allowStage); err != nil {
			b.Fatal(err)
		}
		latencies[i] = time.Since(start).Nanoseconds()
		total += len(chunks[i].Events)
	}
	b.StopTimer()
	b.ReportMetric((capturedFamilyCPU(b)-cpuStarted)*1000/float64(b.N), "cpu_ms/chunk")
	// Verify every submitted position and exact wire request, not just counts.
	for _, chunk := range chunks[:b.N] {
		got := map[uint8]StagedEvent{}
		for _, owner := range m.Owners {
			rows, err := l.LoadStageChunk(ctx, owner, chunk.Receipt)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				b.Fatal(err)
			}
			for _, row := range rows {
				if _, ok := got[row.Position]; ok {
					b.Fatal("duplicate captured position")
				}
				got[row.Position] = row
			}
		}
		if len(got) != len(chunk.Events) {
			b.Fatal("captured chunk lost discoveries")
		}
		for _, want := range chunk.Events {
			actual, ok := got[want.Position]
			if !ok || actual.Request != want.Request || actual.SourceEvidenceID != want.SourceEvidenceID || actual.SourceRepeated != want.SourceRepeated || want.Target.ID != 0 && actual.Target.ID != want.Target.ID {
				b.Fatal("captured stage round trip changed request/provenance/identity")
			}
		}
	}
	b.ReportMetric(float64(total)/float64(b.N), "events/chunk")
	if path := os.Getenv("DELVER_FRONTIERLAB_LATENCIES"); path != "" {
		raw, _ := json.Marshal(map[string]interface{}{"scope": "staged representation, no admission/coalescing", "engine": engine, "ns": latencies, "events": total, "chunks": b.N})
		if err = os.WriteFile(path, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
}
