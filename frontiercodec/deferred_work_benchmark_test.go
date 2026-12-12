package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// This screen measures the actual captured backlog's inspection cost. It
// includes model construction measurements separately; it is not crawl RPS,
// and it does not acknowledge or discard a source event.
func BenchmarkCapturedDeferredInspection(b *testing.B) {
	b.StopTimer()
	ctx := context.Background()
	policyPath, err := filepath.EvalSymlinks(os.Getenv("DELVER_FRONTIERLAB_PROTECTION"))
	if err != nil || !strings.HasPrefix(policyPath, "/var/lib/delver-experiments/") {
		b.Fatal("isolated policy required", err)
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	digest := policy.DestinationDigest()
	if digest != os.Getenv("DELVER_FRONTIERLAB_POLICY_DIGEST") {
		b.Fatal("current policy proof required")
	}
	rawChunks := loadCapturedStaged(b)
	var chunks []capturedStagedChunk
	refs := map[string]IdentityRef{}
	events := 0
	for _, chunk := range rawChunks {
		clean := capturedStagedChunk{Receipt: chunk.Receipt}
		for _, event := range chunk.Events {
			allowed := true
			for _, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
				if ref.URI != "" {
					if e := policy.Check(ref.URI); errors.Is(e, protection.ErrBlocked) {
						allowed = false
					} else if e != nil {
						b.Fatal(e)
					}
				}
			}
			if !allowed {
				continue
			}
			clean.Events = append(clean.Events, event)
			events++
			for _, ref := range []IdentityRef{event.Target, event.Source, event.Scope} {
				if ref.URI == "" {
					continue
				}
				old, known := refs[ref.URI]
				if known && old.ID > 0 && ref.ID > 0 && old.ID != ref.ID {
					b.Fatal("captured identity conflict")
				}
				if !known || ref.ID > 0 {
					refs[ref.URI] = ref
				}
			}
		}
		if len(clean.Events) > 0 {
			chunks = append(chunks, clean)
		}
	}
	if len(chunks) == 0 || events > 131072 {
		b.Fatal("bounded actual cohort required")
	}
	root := os.Getenv("DELVER_FRONTIERLAB_SCRATCH")
	if !strings.HasPrefix(root, "/var/lib/delver-experiments/") {
		b.Fatal("isolated scratch required")
	}
	root, err = os.MkdirTemp(root, "deferred92-")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(root)
	m, err := NewManifest("badger", strings.Repeat("a", 64), 4, 64<<20)
	if err != nil {
		b.Fatal(err)
	}
	l, err := Create(filepath.Join(root, "shards"), m)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()

	primary, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_INPUT"))
	if err != nil {
		b.Fatal(err)
	}
	defer primary.Close()
	scan := bufio.NewScanner(primary)
	scan.Buffer(make([]byte, 65536), 2<<20)
	for scan.Scan() {
		row, err := ProjectPrimary(scan.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		if ref, needed := refs[row.URI]; needed {
			if ref.ID > 0 && ref.ID != row.ID {
				b.Fatal("captured primary identity conflict")
			}
			ref.ID = row.ID
			refs[row.URI] = ref
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if _, err = primary.Seek(0, 0); err != nil {
		b.Fatal(err)
	}
	var list []IdentityRef
	for _, ref := range refs {
		list = append(list, ref)
	}
	// Assign all captured known IDs before allocating unknown references.
	sort.Slice(list, func(i, j int) bool {
		if (list[i].ID > 0) != (list[j].ID > 0) {
			return list[i].ID > 0
		}
		return list[i].URI < list[j].URI
	})
	for start := 0; start < len(list); start += 128 {
		if _, err = l.InternReferences(ctx, list[start:min(start+128, len(list))]); err != nil {
			b.Fatal(err)
		}
	}
	scan = bufio.NewScanner(primary)
	scan.Buffer(make([]byte, 65536), 2<<20)
	for scan.Scan() {
		row, err := ProjectPrimary(scan.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		ref, needed := refs[row.URI]
		if !needed {
			continue
		}
		if ref.ID > 0 && ref.ID != row.ID {
			b.Fatal("primary identity mismatch")
		}
		c, err := CandidateFromPending(row)
		if err != nil {
			b.Fatal(err)
		}
		allowed := true
		for _, uri := range []string{row.URI, c.Candidate.Request.Origin, c.Candidate.Request.ScopeRoot} {
			if uri != "" && policy.Check(uri) != nil {
				allowed = false
			}
		}
		if !allowed {
			continue
		}
		owner, err := m.RouteCanonicalSite(row.Site)
		if err != nil {
			b.Fatal(err)
		}
		err = l.WithURLMutation(owner, func(e Engine) error {
			id, _, err := lookupIdentity(ctx, e, row.URI)
			if err != nil {
				return err
			}
			if id != row.ID {
				return fmt.Errorf("primary stable ID was not preloaded")
			}
			_, hot, err := splitRecord(row)
			if err != nil {
				return err
			}
			return e.Commit(ctx, []Mutation{{Record: Record{identity("state/", id), hot}}})
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	fence := func(rows []message.FetcherRequest, commit func() error) error {
		var urls []string
		for _, r := range rows {
			urls = append(urls, r.URI, r.Origin, r.ScopeRoot)
		}
		return policy.GuardMany(urls, commit)
	}
	owners := make([]Owner, len(chunks))
	for i, chunk := range chunks {
		source := chunk.Events[0].Source.Site
		if source == "" {
			source = chunk.Events[0].Target.Site
		}
		if _, err = l.StageChunk(ctx, chunk.Receipt, source, chunk.Events, fence); err != nil {
			b.Fatal(err)
		}
		owners[i], err = m.RouteCanonicalSite(source)
		if err != nil {
			b.Fatal(err)
		}
	}
	candidate := os.Getenv("DELVER_FRONTIERLAB_DEFERRED") == "1"
	start := time.Now()
	cpu := capturedFamilyCPU(b)
	newURLs := 0
	if candidate {
		for i, chunk := range chunks {
			result, err := l.CopyDeferredChunk(ctx, owners[i], chunk.Receipt, policy)
			if err != nil {
				b.Fatal(err)
			}
			newURLs += result.NewURLs
		}
	}
	construction := time.Since(start)
	constructionCPU := capturedFamilyCPU(b) - cpu
	// Untimed reference decision for every URL: all of its variants must be no-ops.
	expected := map[int64]bool{}
	inspectEvent := func(r Reader, event StagedEvent) (bool, error) {
		row, err := LoadPending(ctx, r, event.Target.ID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		c, err := CandidateFromPending(row)
		if err != nil {
			return false, err
		}
		return !c.TrapExcluded && frontiermodel.StateNeutralDiscovery(c.Candidate, event.Request, ""), nil
	}
	for i, chunk := range chunks {
		loaded, err := l.LoadStageChunk(ctx, owners[i], chunk.Receipt)
		if err != nil {
			b.Fatal(err)
		}
		for _, event := range loaded {
			owner, _ := m.RouteCanonicalSite(event.Target.Site)
			err = l.WithReadView(ctx, owner, func(r Reader) error {
				neutral, err := inspectEvent(r, event)
				if err != nil {
					return err
				}
				old, seen := expected[event.Target.ID]
				expected[event.Target.ID] = neutral && (!seen || old)
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	}
	cpu = capturedFamilyCPU(b)
	start = time.Now()
	b.ResetTimer()
	b.StartTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		actual := map[int64]bool{}
		if candidate {
			for _, owner := range m.Owners {
				err = l.WithReadView(ctx, owner, func(r Reader) error {
					var after []byte
					for {
						rows, err := r.Scan(ctx, []byte("deferred/head/"), after, 128)
						if err != nil {
							return err
						}
						for _, v := range rows {
							var h DeferredHead
							if err = json.Unmarshal(v.Value, &h); err != nil {
								return err
							}
							row, err := LoadPending(ctx, r, h.ID)
							if errors.Is(err, ErrNotFound) {
								actual[h.ID] = false
								continue
							}
							if err != nil {
								return err
							}
							c, err := CandidateFromPending(row)
							if err != nil {
								return err
							}
							actual[h.ID] = h.NeutralFor(c, "", digest)
						}
						if len(rows) < 128 {
							return nil
						}
						after = rows[len(rows)-1].Key
					}
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		} else {
			for i, chunk := range chunks {
				loaded, err := l.LoadStageChunk(ctx, owners[i], chunk.Receipt)
				if err != nil {
					b.Fatal(err)
				}
				for _, event := range loaded {
					owner, _ := m.RouteCanonicalSite(event.Target.Site)
					err = l.WithReadView(ctx, owner, func(r Reader) error {
						neutral, err := inspectEvent(r, event)
						if err != nil {
							return err
						}
						old, seen := actual[event.Target.ID]
						actual[event.Target.ID] = neutral && (!seen || old)
						return nil
					})
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		}
		if !reflect.DeepEqual(expected, actual) {
			b.Fatal("per-URL effect summary differs from complete original event evaluation")
		}
	}
	b.StopTimer()
	elapsed := time.Since(start)
	usedCPU := capturedFamilyCPU(b) - cpu
	b.ReportMetric(float64(events*b.N)/elapsed.Seconds(), "inspected_events/s")
	b.ReportMetric(usedCPU*1000/float64(b.N), "cpu_ms/pass")
	b.ReportMetric(float64(len(expected)), "unique_urls")
	b.ReportMetric(float64(events), "captured_events")
	b.ReportMetric(construction.Seconds(), "construction_s")
	b.ReportMetric(constructionCPU, "construction_cpu_s")
	b.ReportMetric(float64(newURLs), "constructed_url_heads")
	b.ReportAllocs()
}
