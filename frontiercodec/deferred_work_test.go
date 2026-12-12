package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func deferredChunkFixture(t *testing.T, s *WorkerStore, id string, n int) (Owner, string, []StagedEvent) {
	t.Helper()
	ctx := context.Background()
	requests := make([]message.FetcherRequest, n)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("https://target-%d.test/page", i%3), Origin: fmt.Sprintf("https://source-%d.example.net/page", i%5), Depth: 7 - i%7, Hops: i % 3}
	}
	if err := s.StageDiscovery(ctx, id, requests); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(id))
	receipt := fmt.Sprintf("discovery/%x/%08d", hash, 0)
	owner, err := s.lab.manifest.RouteCanonicalSite("example.net")
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil {
		t.Fatal(err)
	}
	return owner, receipt, events
}
func countDeferred(t *testing.T, l *Lab, prefix string) int {
	t.Helper()
	n := 0
	for _, owner := range l.manifest.Owners {
		if err := l.WithReadView(context.Background(), owner, func(r Reader) error {
			var after []byte
			for {
				rows, err := r.Scan(context.Background(), []byte(prefix), after, 128)
				if err != nil {
					return err
				}
				n += len(rows)
				if len(rows) < 128 {
					return nil
				}
				after = rows[len(rows)-1].Key
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	return n
}
func TestDeferredWorkRetainsEveryOrderedVariantAndReceipt(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			s := workerStoreFixture(t, shards, 8, 8)
			owner, receipt, events := deferredChunkFixture(t, s, "first", 100)
			copied, err := s.lab.CopyDeferredChunk(ctx, owner, receipt, s.policy)
			if err != nil || copied.Events != 100 || copied.NewURLs != 3 || copied.Replayed {
				t.Fatal(copied, err)
			}
			replay, err := s.lab.CopyDeferredChunk(ctx, owner, receipt, s.policy)
			if err != nil || !replay.Replayed || replay.NewURLs != 0 {
				t.Fatal(replay, err)
			}
			if countDeferred(t, s.lab, "deferred/head/") != 3 || countDeferred(t, s.lab, "deferred/variant/") != 100 {
				t.Fatal("lost or duplicated deferred work")
			}
			source, err := s.lab.LoadStageChunk(ctx, owner, receipt)
			if err != nil || len(source) != 100 {
				t.Fatal(len(source), err)
			}
			counts, err := s.Counts()
			if err != nil || counts["pending"] != 0 {
				t.Fatal(counts, err)
			}
			target := events[0].Target
			destination, _ := s.lab.manifest.RouteCanonicalSite(target.Site)
			var after []byte
			var got []DeferredVariant
			for {
				part, cursor, err := s.lab.DeferredVariants(ctx, destination, target.ID, after, 7)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, part...)
				if len(part) < 7 {
					break
				}
				after = cursor
			}
			var expected []StagedEvent
			for _, event := range events {
				if event.Target.ID == target.ID {
					expected = append(expected, event)
				}
			}
			if len(got) != len(expected) {
				t.Fatal(len(got), len(expected))
			}
			for i, v := range got {
				want := expected[i]
				if v.Receipt != receipt || v.Event.Position != want.Position || v.Event.Target.ID != target.ID || v.Event.Request.Depth != want.Request.Depth || v.Event.Request.Hops != want.Request.Hops || v.Event.Source.ID != want.Source.ID || v.Event.SourceRepeated != want.SourceRepeated || v.Event.SourceEvidenceID != want.SourceEvidenceID {
					t.Fatal("variant order or provenance changed", i)
				}
			}
			next, _, err := s.lab.MoveShard(ctx, destination)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.lab.DeferredVariants(ctx, destination, target.ID, nil, 7); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale owner read", err)
			}
			if part, _, err := s.lab.DeferredVariants(ctx, next, target.ID, nil, 7); err != nil || len(part) != 7 {
				t.Fatal(len(part), err)
			}
			root := s.lab.root
			if err = s.lab.Close(); err != nil {
				t.Fatal(err)
			}
			s.lab, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.lab.Close() })
			if countDeferred(t, s.lab, "deferred/variant/") != 100 {
				t.Fatal("restart lost variants")
			}
		})
	}
}

type deferredFailure struct {
	Engine
	after bool
	fired *atomic.Bool
}

func (e *deferredFailure) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *deferredFailure) Commit(ctx context.Context, rows []Mutation) error {
	for _, row := range rows {
		if strings.HasPrefix(string(row.Key), "deferred/copy/") && e.fired.CompareAndSwap(false, true) {
			if e.after {
				if err := e.Engine.Commit(ctx, rows); err != nil {
					return err
				}
			}
			return errors.New("synthetic deferred transfer interruption")
		}
	}
	return e.Engine.Commit(ctx, rows)
}
func TestDeferredWorkRecoversUncertainPartCommit(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			s := workerStoreFixture(t, 4, 8, 8)
			ctx := context.Background()
			owner, receipt, _ := deferredChunkFixture(t, s, "uncertain", 100)
			fired := &atomic.Bool{}
			for _, shard := range s.lab.shards {
				shard.engine = &deferredFailure{shard.engine, after, fired}
			}
			if _, err := s.lab.CopyDeferredChunk(ctx, owner, receipt, s.policy); err == nil || !fired.Load() {
				t.Fatal("fault not observed", err)
			}
			for _, shard := range s.lab.shards {
				shard.engine = shard.engine.(*deferredFailure).Engine
			}
			if _, err := s.lab.CopyDeferredChunk(ctx, owner, receipt, s.policy); err != nil {
				t.Fatal(err)
			}
			if countDeferred(t, s.lab, "deferred/variant/") != 100 || countDeferred(t, s.lab, "deferred/head/") != 3 {
				t.Fatal("partial commit duplicated or lost work")
			}
			for _, o := range s.lab.manifest.Owners {
				if err := s.lab.WithReadView(ctx, o, func(r Reader) error {
					rows, err := r.Scan(ctx, []byte("deferred/variant/"), nil, 128)
					if err != nil {
						return err
					}
					for _, row := range rows {
						if strings.Contains(string(row.Value), "https://") {
							return errors.New("canonical URL duplicated in variant")
						}
						var v DeferredVariant
						if err = json.Unmarshal(row.Value, &v); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDeferredSummaryMatchesEveryOriginalNoopDecision(t *testing.T) {
	for _, state := range []string{"pending", "reserved", "dispatched", "retry_wait", "completed", "dedup", "failed", "excluded"} {
		for hops := 0; hops < 4; hops++ {
			for depth := 0; depth < 12; depth++ {
				c := CandidateRecord{ID: 99, Candidate: frontiermodel.Candidate{NormalPinned: true, State: state, Request: message.FetcherRequest{Hops: hops, Depth: depth}}}
				for variant := 0; variant < 9; variant++ {
					c := c
					h := DeferredHead{ID: 99}
					want := true
					for j := 0; j < 17; j++ {
						r := message.FetcherRequest{Depth: (j*7 + depth) % 13, Hops: (j + hops) % 4}
						switch variant {
						case 1:
							if j == 5 {
								r.Attempt = 1
							}
						case 2:
							if j == 5 {
								r.RequestID = "retry"
							}
						case 3:
							if j == 5 {
								r.FrontierGeneration = "generation"
							}
						case 4:
							if j == 5 {
								r.QueuedAt = 1
							}
						case 5:
							if j == 5 {
								r.Host = "host.test"
							}
						case 6:
							if j == 5 {
								r.Protocol = types.ProtocolHTTP
							}
						case 7:
							c.Candidate.NormalPinned = false
						case 8:
							c.Candidate.Repeated = true
						}
						if err := addDeferredSummary(&h, r, "same-policy"); err != nil {
							t.Fatal(err)
						}
						want = want && frontiermodel.StateNeutralDiscovery(c.Candidate, r, "")
					}
					if got := h.NeutralFor(c, "", "same-policy"); got != want {
						t.Fatalf("summary changed ordered reducer result state=%s hops=%d depth=%d variant=%d got=%v want=%v", state, hops, depth, variant, got, want)
					}
					if h.NeutralFor(c, "", "new-policy") {
						t.Fatal("stale protection proof accepted")
					}
					c.TrapExcluded = true
					if h.NeutralFor(c, "", "same-policy") {
						t.Fatal("trap exclusion bypassed")
					}
				}
			}
		}
	}
}
func TestDeferredCopyRejectsBlockedSourceBeforeCommit(t *testing.T) {
	s := workerStoreFixture(t, 4, 8, 8)
	owner, receipt, _ := deferredChunkFixture(t, s, "late-policy", 100)
	cfg := s.policy.Configuration()
	entries := []protection.Entry{{Value: "example.net", Domain: true}}
	if err := s.policy.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	if _, err := s.lab.CopyDeferredChunk(context.Background(), owner, receipt, s.policy); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked source copied", err)
	}
	if countDeferred(t, s.lab, "deferred/variant/") != 0 {
		t.Fatal("blocked metadata committed")
	}
}
