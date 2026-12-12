package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// Exercise the actual worker-analysis shape against the native pinned reader.
// This is a preparation/commit integration test, not runtime activation: the
// latter still requires ownership, version fencing and protection cleanup.
func TestCompactAnalysisAndReportInputShareNativeCommit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := pebble.Open(filepath.Join(root, "native"), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	view := spineView{reader: newSpineReadView(db.NewSnapshot())}
	defer view.reader.release()
	store := &SpineStore{db: db}
	reader := spineEvidenceReader{store: store, view: &view}
	batch := db.NewBatch()
	defer batch.Close()
	settings := repetition.Default()
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analyzer.Clock = func() time.Time { return time.Unix(1800000000, 0) }
	var last message.CompositeAnalysis
	for step := 0; step < 3; step++ {
		uri, host := fmt.Sprintf("https://site-%d.test/", step), fmt.Sprintf("site-%d.test", step)
		signature := make(trap.HashVector, 64)
		for i := range signature {
			signature[i] = uint64(i + 1)
		}
		o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20}
		links := features.URIs{"https://destination.test/page"}
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(step + 1)}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.UrlField: links, features.AdversarialField: features.Adversarial{Structure: &o}}}
		analysis, err = content.Prepare(analysis, fmt.Sprint(step), settings, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		var projections []repetition.Update
		prepared, err := codec.PrepareCompactAnalysis(ctx, reader, analyzer, nil, fmt.Sprint(step), analysis, links, true, codec.EvidenceCallbacks{AllocateSourceID: func(string, string) (int64, error) { return int64(9007199254740993 + step), nil }, MarkRouting: func() error { return nil }, Project: func(u repetition.Update) error { projections = append(projections, u); return nil }})
		if err != nil || !prepared.Changed || prepared.GatewayBlocked {
			t.Fatal(step, err)
		}
		if err := prepared.Revalidate(); err != nil {
			t.Fatal(err)
		}
		for _, row := range prepared.Mutations {
			raw := row.Value
			if row.Delete {
				raw = nil
			}
			if err := preparedURLSet(&view, batch, spineEvidenceKey(row.Key), raw); err != nil {
				t.Fatal(err)
			}
		}
		out, err := json.Marshal(ReportEffect{Sequence: uint64(step + 1), Identity: prepared.Receipt, Repeated: projections})
		if err != nil {
			t.Fatal(err)
		}
		if err := batch.Set(spineKey('e', uint64(step+1)), out, nil); err != nil {
			t.Fatal(err)
		}
		last = analysis
	}
	if _, closer, err := db.Get(spineKey('e', 1)); err != pebble.ErrNotFound {
		if closer != nil {
			closer.Close()
		}
		t.Fatal("report input visible before owner commit", err)
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	committed := &spineView{reader: newSpineReadView(db.NewSnapshot()), Next: 4}
	defer committed.reader.release()
	store.view.Store(committed)
	updates, through, err := store.ReadReportSource(ctx, 0, 128)
	if err != nil || len(updates) != 3 || through != 3 {
		t.Fatal("missing native report prefix", len(updates), through, err)
	}
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	for replay := 0; replay < 2; replay++ {
		if _, err := receiver.ApplyReportSource(ctx, "native/evidence", 0, 3, updates); err != nil {
			t.Fatal(err)
		}
		if revision, err := receiver.RepeatedRevision(ctx); err != nil || revision != 3 {
			t.Fatal("projection replay changed revision", revision, err)
		}
	}
	replayed, err := codec.PrepareCompactAnalysis(ctx, spineEvidenceReader{store: store, view: committed}, analyzer, nil, "2", last, features.URIs{"https://destination.test/page"}, true, codec.EvidenceCallbacks{})
	if err != nil || replayed.Changed || len(replayed.Mutations) != 0 {
		t.Fatal("committed analysis replay was not idempotent", err)
	}
}

func TestNativeCompactAnalysisCommitReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "owner")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	settings := repetition.Default()
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analyzer.Clock = func() time.Time { return time.Unix(1800000000, 0) }
	commits := 0
	s.commitBatch = func(batch *pebble.Batch) error { commits++; return batch.Commit(pebble.Sync) }
	var last message.CompositeAnalysis
	for step := 0; step < 3; step++ {
		uri, host := fmt.Sprintf("https://site-%d.test/", step), fmt.Sprintf("site-%d.test", step)
		signature := make(trap.HashVector, 64)
		for i := range signature {
			signature[i] = uint64(i + 1)
		}
		o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20}
		links := features.URIs{"https://destination.test/page"}
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(step + 1)}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.UrlField: links, features.AdversarialField: features.Adversarial{Structure: &o}}}
		analysis, err = content.Prepare(analysis, fmt.Sprint(step), settings, policy, false)
		if err != nil {
			t.Fatal(err)
		}
		result, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, fmt.Sprint(step), analysis, links, true)
		if err != nil || result.ReportSequence == 0 || result.GatewayBlocked || len(result.ExcludedSites) != 0 {
			t.Fatal(step, result, err)
		}
		if commits != step+1 {
			t.Fatal("analysis and report did not share one synchronous owner commit", commits)
		}
		if _, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, fmt.Sprint(step), analysis, links, true); err != nil || commits != step+1 {
			t.Fatal("replay committed again", commits, err)
		}
		last = analysis
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	raw, closer, err := s.db.Get([]byte("format"))
	if err != nil {
		t.Fatal(err)
	}
	format := string(raw)
	closer.Close()
	if format != "resident-spine-14" {
		t.Fatal("evidence did not install its format fence", format)
	}
	if err := s.CleanupCompactEvidence(ctx, func(string) bool { return false }, false); err != nil {
		t.Fatal("compact evidence verification failed", err)
	}
	if _, _, _, err := (&SpinePageBackend{Store: s}).CleanupMetadata(ctx, 0, func(string) bool { return false }, false); err != nil {
		t.Fatal("projection verification failed", err)
	}
	if err := s.verifyMovementProtection(ctx); err != nil {
		t.Fatal("movement protection audit failed", err)
	}
	before := s.syncCommits.Load()
	if _, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, "2", last, features.URIs{"https://destination.test/page"}, true); err != nil || s.syncCommits.Load() != before {
		t.Fatal("restart replay changed evidence", err)
	}
	updates, _, err := s.ReadReportSource(ctx, 0, 128)
	if err != nil || len(updates) != 3 {
		t.Fatal("restart lost report input", len(updates), err)
	}
}

func TestNativeAnalysisGuardRejectionDoesNotPoisonOwner(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, failure := range []error{protection.ErrChanged, nil} {
		before := s.syncCommits.Load()
		err := s.submit(context.Background(), spineRequest{commitGuard: func(func() error) error { return failure }, apply: func(_ *spineView, batch *pebble.Batch) error {
			return batch.Set([]byte("rejected"), []byte("metadata"), nil)
		}}).err
		if err == nil || s.failure.Load() != nil || s.syncCommits.Load() != before {
			t.Fatal("guard rejection committed or poisoned the owner", err)
		}
		if _, closer, err := s.db.Get([]byte("rejected")); !errors.Is(err, pebble.ErrNotFound) {
			if closer != nil {
				closer.Close()
			}
			t.Fatal("rejected analysis became durable", err)
		}
	}
	if err := s.submit(context.Background(), spineRequest{apply: func(_ *spineView, batch *pebble.Batch) error {
		return batch.Set([]byte("unrelated"), []byte("metadata"), nil)
	}}).err; err != nil {
		t.Fatal("unrelated work did not recover", err)
	}
}

func TestCompactAnalysisRejectsIncompleteShardLocalEvidenceView(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", []int{0}, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := s.syncCommits.Load()
	if _, err := s.commitCompactAnalysisSingleOwner(context.Background(), frontier.EvidenceAnalyzer{}, "delivery", message.CompositeAnalysis{}, nil, true); err == nil || s.syncCommits.Load() != before {
		t.Fatal("shard-local snapshot was treated as complete family evidence", err)
	}
}

func TestNativeCompactAnalysisFailureBoundariesPreserveWork(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			if _, err := s.AppendUniform(ctx, "existing", []Work{{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}}); err != nil {
				t.Fatal(err)
			}
			settings := repetition.Default()
			analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
			if err != nil {
				t.Fatal(err)
			}
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://source.test/"}, Success: false, Timestamp: 1}}
			failure := errors.New("controlled analysis commit boundary failure")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if _, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, "delivery", analysis, nil, true); !errors.Is(err, failure) {
				t.Fatal("commit fault missed", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			before := s.syncCommits.Load()
			if _, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, "delivery", analysis, nil, true); err != nil {
				t.Fatal(err)
			}
			wantCommits := uint64(1)
			if afterCommit {
				wantCommits = 0
			}
			if got := uint64(s.syncCommits.Load() - before); got != wantCommits {
				t.Fatal("recovery did not honor durable receipt", got, wantCommits)
			}
			if pending, _, _, _ := s.Counts(); pending != 1 {
				t.Fatal("analysis recovery lost unrelated pending work", pending)
			}
			updates, _, err := s.ReadReportSource(ctx, 0, 128)
			if err != nil || len(updates) != 1 {
				t.Fatal("analysis recovery duplicated or lost report input", len(updates), err)
			}
		})
	}
}
