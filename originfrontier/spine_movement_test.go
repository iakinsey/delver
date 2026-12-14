package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func spineMovementDigest(t *testing.T, s *SpineStore) string {
	t.Helper()
	it, err := s.db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	h := sha256.New()
	var n [8]byte
	for it.First(); it.Valid(); it.Next() {
		k := string(it.Key())
		if k == "owner" || k == "owner/handoff" || k == "format" {
			continue
		}
		for _, raw := range [][]byte{it.Key(), it.Value()} {
			binary.BigEndian.PutUint64(n[:], uint64(len(raw)))
			h.Write(n[:])
			h.Write(raw)
		}
	}
	if err = it.Error(); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestSpineFrozenMovementPreservesAllNamespacesAndFencesSource(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "source")
	s, err := OpenSpineStore(path, "old-owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	work := []Work{{URL: "https://site.test/a", Origin: "https://site.test", Site: "site.test"}, {URL: "https://site.test/b", Origin: "https://site.test", Site: "site.test"}}
	work = append(work, Work{URL: "https://site.test/exempt", Origin: "https://site.test", Site: "site.test", Source: "https://family.test/", Depth: 3, Hops: 1, RepeatedExempt: true})
	pages, err := s.Append(ctx, "input", work)
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	b := &SpinePageBackend{Store: s}
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[0].URL}, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.SaveDelivery(ctx, seq, 0, "delivery", []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = b.RetryDelivery(ctx, seq, 0, "delivery", 2); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, uint64(seq), []int{1}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "record", AccountURLs: true, Edges: []report.URL{{URI: work[0].URL, Origin: "https://source.test/"}}, Visited: []string{work[0].URL}, Routing: &NativeRouting{Source: work[0].URL, Parts: []RoutingPart{{Target: "destination-shard", Work: []Work{work[1]}}}}}); err != nil {
		t.Fatal(err)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	if err = s.setSurveyMode(ctx, true, surveySettingsEpoch(&settings)); err != nil {
		t.Fatal(err)
	}
	profile, err := trap.BuildPageEvidence(work[0].URL, "", trap.Digest("harmless fixture"), trap.HashVector{1, 2, 3}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	finding, err := s.observePattern(ctx, "movement-observation", 1, profile, settings)
	if err != nil {
		t.Fatal(err)
	}
	probe := work[0]
	probe.RequestID = "movement-probe"
	if ok, err := s.reserveSiteSurvey(ctx, probe, finding, settings.Survey.Effective()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	before := spineMovementDigest(t, s)
	handoff, err := s.Freeze(ctx)
	if err != nil || !handoff.Frozen {
		t.Fatal(handoff, err)
	}
	again, err := s.Freeze(ctx)
	if err != nil || again != handoff {
		t.Fatal(again, err)
	}
	if _, err = s.Append(ctx, "forbidden", work); !errors.Is(err, ErrFenced) {
		t.Fatal("stale source write", err)
	}
	if err = s.Complete(ctx, uint64(seq), []int{0}); !errors.Is(err, ErrFenced) {
		t.Fatal("stale completion", err)
	}
	if _, ok := s.Head(work[0].Origin, BreadthFirst); ok {
		t.Fatal("frozen source returned a head")
	}
	if _, err = b.ReadyOriginHeads(ctx, PageOriginHead{}, 128); !errors.Is(err, ErrFenced) {
		t.Fatal("frozen origin directory", err)
	}
	export := filepath.Join(root, "export")
	if err = s.ExportFrozen(ctx, export, handoff); err != nil {
		t.Fatal(err)
	}
	if err = s.ExportFrozen(ctx, export, handoff); err == nil {
		t.Fatal("overwrote an existing checkpoint")
	}
	moved, err := AdoptFrozenSpineStore(ctx, export, "new-owner", handoff, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if after := spineMovementDigest(t, moved); after != before {
		t.Fatal("migration changed logical state", before, after)
	}
	frame, err := moved.Frame(ctx, uint64(seq))
	if err != nil || len(frame.Work) != 3 || frame.Work[2] != work[2] {
		t.Fatal("movement lost reversible exemption metadata", frame, err)
	}
	accounting, err := moved.readURLCounts(ctx, "")
	if err != nil || accounting.Known != 1 || accounting.Visited != 1 {
		t.Fatal("movement lost native URL receipts or totals", accounting, err)
	}
	routing, err := moved.RoutingParts(ctx, 0, 128)
	if err != nil || len(routing) != 1 || len(routing[0].Work) != 1 || routing[0].Work[0].URL != work[1].URL {
		t.Fatal("movement lost source-owned routing", routing, err)
	}
	if err = moved.RetireRouting(ctx, []uint64{routing[0].Sequence}); err != nil {
		t.Fatal(err)
	}
	states, err := (&SpinePageBackend{Store: moved}).FrameDeliveries(ctx, seq)
	if err != nil || states[0].Attempts != 2 || !states[0].Saved || len(states[0].Outputs) != 1 {
		t.Fatal(states, err)
	}
	if err = moved.Complete(ctx, uint64(seq), []int{0}); err != nil {
		t.Fatal(err)
	}
	afterWork := spineMovementDigest(t, moved)
	if err = moved.Close(); err != nil {
		t.Fatal(err)
	}
	// Idempotent adoption must preserve work completed after ownership changed.
	moved, err = AdoptFrozenSpineStore(ctx, export, "new-owner", handoff, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if after := spineMovementDigest(t, moved); after != afterWork {
		t.Fatal("adoption replay lost new work")
	}
	if err = moved.Close(); err != nil {
		t.Fatal(err)
	}
	if old, err := OpenSpineStore(export, "old-owner", allTestBuckets(), 4, policy); !errors.Is(err, ErrFenced) {
		if old != nil {
			old.Close()
		}
		t.Fatal("destination accepted old token", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if old, err := OpenSpineStore(path, "old-owner", allTestBuckets(), 4, policy); !errors.Is(err, ErrFenced) {
		if old != nil {
			old.Close()
		}
		t.Fatal("source resumed after reopen", err)
	}
}

func TestSpineFreezeFailedSyncDoesNotPublishFence(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "source")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("failed sync")
	s.commitBatch = func(*pebble.Batch) error { return sentinel }
	if _, err = s.Freeze(ctx); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if s.view.Load().Frozen {
		t.Fatal("failed sync published freeze")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.view.Load().Frozen {
		t.Fatal("failed fence survived restart")
	}
}

func TestSpineFrozenExportResumesAndRejectsStaleProtection(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "source")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := h
	wrong.Epoch++
	if other, err := ResumeFrozenSpineStore(path, wrong, allTestBuckets(), 4, policy); !errors.Is(err, ErrFenced) {
		if other != nil {
			other.Close()
		}
		t.Fatal(err)
	}
	s, err = ResumeFrozenSpineStore(path, h, allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Append(ctx, "no", []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}}); !errors.Is(err, ErrFenced) {
		t.Fatal(err)
	}
	export := filepath.Join(t.TempDir(), "copy")
	if err = s.ExportFrozen(ctx, export, h); err != nil {
		t.Fatal(err)
	}
	state := policy.Snapshot()
	list := protection.List{ID: "later", Name: "Later", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "later.test", Domain: true}}}
	if err = policy.Update(state.Revision, append(state.Lists, list), state.Rules); err != nil {
		t.Fatal(err)
	}
	if err = s.ExportFrozen(ctx, filepath.Join(t.TempDir(), "stale"), h); !errors.Is(err, protection.ErrChanged) {
		t.Fatal("export ignored protection revision", err)
	}
	if other, err := AdoptFrozenSpineStore(ctx, export, "new-owner", h, 4, policy); err == nil {
		other.Close()
		t.Fatal("adopted stale protection")
	}
}

func TestSpineMovementAcrossPhysicalLayouts(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			root := t.TempDir()
			layout, err := NewLayout(root, count)
			if err != nil {
				t.Fatal(err)
			}
			stores := make([]*SpineStore, count)
			sites := make([]string, count)
			sequences := make([]uint64, count)
			defer func() {
				for _, s := range stores {
					if s != nil {
						s.Close()
					}
				}
			}()
			for i := range stores {
				for n := 0; ; n++ {
					site := fmt.Sprintf("site-%d.test", n)
					if layout.Owner(site) == i {
						sites[i] = site
						break
					}
				}
				stores[i], err = OpenSpineStore(layout.Shards[i].Path, layout.Shards[i].Token, layout.Buckets(i), 64/count, policy)
				if err != nil {
					t.Fatal(err)
				}
				site := sites[i]
				pages, err := stores[i].Append(ctx, "input", []Work{{URL: "https://" + site + "/a", Origin: "https://" + site, Site: site}, {URL: "https://" + site + "/b", Origin: "https://" + site, Site: site}})
				if err != nil {
					t.Fatal(err)
				}
				sequences[i] = pages[0].Sequence
			}
			// Holding one owner's synchronous commit must not hold another owner.
			original := stores[0].commitBatch
			entered, release := make(chan struct{}), make(chan struct{})
			stores[0].commitBatch = func(b *pebble.Batch) error { close(entered); <-release; return original(b) }
			type frozen struct {
				h   SpineHandoff
				err error
			}
			done := make(chan frozen, 1)
			go func() { h, e := stores[0].Freeze(ctx); done <- frozen{h, e} }()
			<-entered
			if count > 1 {
				other := make(chan error, 1)
				go func() { other <- stores[1].Complete(ctx, sequences[1], []int{0}) }()
				select {
				case e := <-other:
					if e != nil {
						close(release)
						t.Fatal(e)
					}
				case <-time.After(2 * time.Second):
					close(release)
					t.Fatal("one shard blocked another")
				}
			}
			close(release)
			f := <-done
			if f.err != nil {
				t.Fatal(f.err)
			}
			export := filepath.Join(root, "moved")
			if err = stores[0].ExportFrozen(ctx, export, f.h); err != nil {
				t.Fatal(err)
			}
			destination, err := AdoptFrozenSpineStore(ctx, export, "new-owner", f.h, 64/count, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer destination.Close()
			if p, c, _, _ := destination.Counts(); p != 2 || c != 0 {
				t.Fatal(p, c)
			}
			if err = destination.Complete(ctx, sequences[0], []int{0}); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < count; i++ {
				if _, ok := stores[i].Head("https://"+sites[i], BreadthFirst); !ok {
					t.Fatal("unmoved shard lost its head", i)
				}
			}
		})
	}
}

func TestSpineExportRejectsUnpurgedRecordsDespiteCurrentPolicyDigest(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Append(ctx, "input", []Work{{URL: "http://blocked.test/a", Origin: "http://blocked.test", Site: "blocked.test"}}); err != nil {
		t.Fatal(err)
	}
	state := policy.Snapshot()
	list := protection.List{ID: "block", Name: "Block", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}
	if err = policy.Update(state.Revision, append(state.Lists, list), state.Rules); err != nil {
		t.Fatal(err)
	}
	h, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.ProtectionDigest != policy.RecoveryPolicy().Digest {
		t.Fatal("fixture requires matching current digest")
	}
	if err = s.ExportFrozen(ctx, filepath.Join(t.TempDir(), "export"), h); err == nil {
		t.Fatal("export copied blocked pending data")
	}
	if pending, _, _, _ := s.Counts(); pending != 1 {
		t.Fatal("verification changed source state", pending)
	}
}

func TestSpineMovementProtectionAuditContinuesPastBoundedPages(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	backend := &SpinePageBackend{Store: s}
	type slotRef struct {
		seq  int64
		slot int
		work Work
	}
	var refs []slotRef
	for start := 0; start < 257; start += 128 {
		var work []Work
		for n := start; n < min(start+128, 257); n++ {
			work = append(work, Work{URL: fmt.Sprintf("https://site.test/%d", n), Origin: "https://site.test", Site: "site.test"})
		}
		pages, e := s.Append(ctx, fmt.Sprint("input-", start), work)
		if e != nil {
			t.Fatal(e)
		}
		for n, w := range work {
			refs = append(refs, slotRef{int64(pages[0].Sequence), n, w})
		}
	}
	for n := 0; n < 129; n++ {
		ref := refs[n]
		if err = backend.FailDelivery(ctx, ref.seq, ref.slot, fmt.Sprint("failed-", n), ref.work, 1); err != nil {
			t.Fatal(err)
		}
		if _, err = s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprint("metadata-", n), Edges: []report.URL{{URI: ref.work.URL, Origin: "https://source.test/"}}}); err != nil {
			t.Fatal(err)
		}
	}
	before := spineMovementDigest(t, s)
	h, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(root, "export")
	if err = s.ExportFrozen(ctx, export, h); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, export, "new-owner", h, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	if got := spineMovementDigest(t, moved); got != before {
		t.Fatal("bounded audit or movement changed state")
	}
}
