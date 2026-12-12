package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func nativePurgeFixture(t *testing.T, path string) (*SpineStore, *protection.Policy) {
	t.Helper()
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendUniform(ctx, "unrelated", []Work{{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}}); err != nil {
		s.Close()
		t.Fatal(err)
	}
	repeated := repetition.Default()
	settings := trap.Default()
	settings.Automatic = false
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &repeated, Traps: &settings})
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	analyzer.Clock = func() time.Time { return time.Unix(1800000000, 0) }
	analyzer.TrapClock = analyzer.Clock
	sig := make(trap.HashVector, 64)
	for i := range sig {
		sig[i] = uint64(i + 1)
	}
	for i, host := range []string{"blocked.test", "safe.test", "other.test"} {
		uri := "https://" + host + "/page"
		o := trap.Observation{URI: uri, Site: host, Signature: sig, Tokens: 20, Links: 12, Patterns: trap.HashVector{1, 2}, Targets: trap.HashVector{uint64(i + 1)}, Destinations: []string{"blocked.test", "safe.test", "other.test"}, CrossSiteLinks: 1}
		links := features.URIs{"https://independent.test/"}
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(i + 1)}, Features: map[string]interface{}{features.TextField: "harmless synthetic astronomy history literature engineering mathematics biology music philosophy geography meteorology architecture language", features.UrlField: links, features.AdversarialField: features.Adversarial{Structure: &o}}}
		if _, err := s.commitCompactAnalysisSingleOwner(ctx, analyzer, fmt.Sprint(i), c, links, true); err != nil {
			s.Close()
			t.Fatal(err)
		}
	}
	return s, policy
}

func TestNativeCompactEvidenceCompletePurgeAndVerification(t *testing.T) {
	ctx := context.Background()
	s, policy := nativePurgeFixture(t, filepath.Join(t.TempDir(), "owner"))
	defer s.Close()
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err := s.CleanupCompactEvidence(ctx, match, false); err == nil {
		t.Fatal("pre-purge audit silently passed")
	}
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err := s.CleanupCompactEvidence(ctx, match, true); err != nil {
		t.Fatal("complete evidence purge failed", err)
	}
	before := s.syncCommits.Load()
	if err := s.CleanupCompactEvidence(ctx, match, false); err != nil || s.syncCommits.Load() != before {
		t.Fatal("verification failed or wrote", err)
	}
	if err := s.CleanupCompactEvidence(ctx, match, true); err != nil || s.syncCommits.Load() != before {
		t.Fatal("completed replay added writes", err)
	}
	if pending, _, _, _ := s.Counts(); pending != 1 {
		t.Fatal("evidence cleanup lost pending URL", pending)
	}
	queue := &PagedQueue{backends: []pageBackend{&SpinePageBackend{Store: s}}}
	if err := queue.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal("queue cleanup did not include every metadata participant", err)
	}
	if err := queue.cleanNativeMetadata(ctx, match, false); err != nil {
		t.Fatal("queue metadata verification failed", err)
	}
	if err := s.verifyMovementProtection(ctx); err != nil {
		t.Fatal("movement audit skipped or rejected cleaned metadata", err)
	}
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	reader := spineEvidenceReader{store: s, view: view}
	for _, host := range []string{"safe.test", "other.test"} {
		if _, err := reader.Get(ctx, []byte("repeated/site/"+host)); err != nil {
			t.Fatal("unrelated site evidence removed", host, err)
		}
	}
}

func TestNativeEvidenceCleanupCanPersistItsOwnProgress(t *testing.T) {
	s, policy := nativePurgeFixture(t, filepath.Join(t.TempDir(), "owner"))
	defer s.Close()
	incident, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	progressed := int64(0)
	ctx := protection.WithCleanupReporter(context.Background(), func(n int64) {
		progressed += n
		incident.State = "purging"
		incident.Cleanup = &protection.CleanupProgress{Phase: "purging", Processed: progressed, Updated: time.Now()}
		if err := policy.SetIncident(incident); err != nil {
			t.Error(err)
		}
	})
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err := s.CleanupCompactEvidence(ctx, match, true); err != nil {
		t.Fatal("progress invalidated cleanup", err)
	}
	if progressed == 0 {
		t.Fatal("fixture never persisted scan progress")
	}
	if err := s.CleanupCompactEvidence(context.Background(), match, false); err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ := s.Counts(); pending != 1 {
		t.Fatal("cleanup lost unrelated pending work", pending)
	}
}

func TestNativeCompactEvidencePurgeResumesLostTargetAcknowledgment(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "owner")
			s, policy := nativePurgeFixture(t, path)
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
			if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
				t.Fatal(err)
			}
			failure := errors.New("controlled family target commit fault")
			s.commitBatch = func(batch *pebble.Batch) error {
				reader := batch.Reader()
				target := false
				for {
					_, key, value, ok, err := reader.Next()
					if err != nil {
						return err
					}
					if !ok {
						break
					}
					if len(value) > 0 && strings.HasPrefix(string(key), string(spineEvidenceKey([]byte("native/family-cleanup/")))) {
						var job struct{ RetainHead bool }
						if err := json.Unmarshal(value, &job); err != nil {
							return err
						}
						target = target || job.RetainHead
					}
				}
				if !target {
					return batch.Commit(pebble.Sync)
				}
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if err := s.CleanupCompactEvidence(ctx, match, true); !errors.Is(err, failure) {
				t.Fatal("target boundary fault was missed", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			var err error
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CleanupCompactEvidence(ctx, match, true); err != nil {
				t.Fatal("cleanup did not recover", err)
			}
			if err := s.CleanupCompactEvidence(ctx, match, false); err != nil {
				t.Fatal(err)
			}
			if pending, _, _, _ := s.Counts(); pending != 1 {
				t.Fatal("recovery lost unrelated pending work", pending)
			}
		})
	}
}

func TestNativeCompactEvidenceCleanupSuppressesOtherQuarantinesOnlyInSelectedRecords(t *testing.T) {
	ctx := context.Background()
	s, policy := nativePurgeFixture(t, filepath.Join(t.TempDir(), "owner"))
	defer s.Close()
	seed := []codec.Mutation{{Record: codec.Record{Key: []byte("trap/gateway/safe.test"), Value: []byte(`{"uri":"https://safe.test/","first":"https://blocked.test/","second":"https://also-blocked.test/"}`)}}, {Record: codec.Record{Key: []byte("trap/gateway/independent.test"), Value: []byte(`{"uri":"https://independent.test/","second":"https://also-blocked.test/"}`)}}}
	if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error { return s.applyCompactCleanup(view, batch, seed) }}).err; err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"blocked.test", "also-blocked.test"} {
		if _, err := policy.Trigger("https://"+host+"/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
			t.Fatal(err)
		}
	}
	if err := s.CleanupCompactEvidence(ctx, func(raw string) bool {
		return strings.Contains(raw, "blocked.test") && !strings.Contains(raw, "also-blocked.test")
	}, true); err != nil {
		t.Fatal("independent quarantine deadlocked selected cleanup", err)
	}
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	reader := spineEvidenceReader{store: s, view: view}
	raw, err := reader.Get(ctx, []byte("trap/gateway/safe.test"))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]interface{}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	if len(row) != 1 || row["uri"] != "https://safe.test/" {
		t.Fatal("selected rewrite retained another quarantined reference", row, string(raw), len(policy.Match("https://safe.test/")))
	}
	if _, err := reader.Get(ctx, []byte("trap/gateway/independent.test")); err != nil {
		t.Fatal("cleanup expanded selection into an unrelated record", err)
	}
}

func TestNativeCompactEvidenceUnknownMatchingRecordIsNotReportedClean(t *testing.T) {
	ctx := context.Background()
	s, _ := nativePurgeFixture(t, filepath.Join(t.TempDir(), "owner"))
	defer s.Close()
	rows := []codec.Mutation{{Record: codec.Record{Key: []byte("unknown/object"), Value: []byte(`{"uri":"https://unsupported.test/"}`)}}}
	if err := s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error { return s.applyCompactCleanup(view, batch, rows) }}).err; err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "unsupported.test") }
	for _, remove := range []bool{false, true} {
		if err := s.CleanupCompactEvidence(ctx, match, remove); err == nil {
			t.Fatal("unknown matching record falsely passed", remove)
		}
	}
}

func TestNativeCompactEvidenceMovementPreservesAllMetadataAndNewWork(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, policy := nativePurgeFixture(t, filepath.Join(root, "source"))
	defer s.Close()
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	q := &PagedQueue{backends: []pageBackend{&SpinePageBackend{Store: s}}}
	if err := q.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal(err)
	}
	before := spineMovementDigest(t, s)
	h, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(root, "export")
	if err := s.ExportFrozen(ctx, exported, h); err != nil {
		t.Fatal("clean evidence checkpoint could not be exported", err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, exported, "moved-owner", h, 4, policy)
	if err != nil {
		t.Fatal("clean evidence checkpoint could not be adopted", err)
	}
	defer func() {
		if moved != nil {
			moved.Close()
		}
	}()
	if got := spineMovementDigest(t, moved); got != before {
		t.Fatal("movement changed evidence or URL state")
	}
	if err := moved.CleanupCompactEvidence(ctx, match, false); err != nil {
		t.Fatal("moved evidence failed protection audit", err)
	}
	newWork := []Work{{URL: "https://fresh.test/", Origin: "https://fresh.test", Site: "fresh.test"}}
	if _, err := s.AppendUniform(ctx, "stale-owner", newWork); !errors.Is(err, ErrFenced) {
		t.Fatal("old owner admitted work", err)
	}
	if _, err := moved.AppendUniform(ctx, "new-work", newWork); err != nil {
		t.Fatal(err)
	}
	after := spineMovementDigest(t, moved)
	if err := moved.Close(); err != nil {
		t.Fatal(err)
	}
	moved = nil
	moved, err = AdoptFrozenSpineStore(ctx, exported, "moved-owner", h, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got := spineMovementDigest(t, moved); got != after {
		t.Fatal("adoption replay lost post-movement work")
	}
	if pending, _, _, _ := moved.Counts(); pending != 2 {
		t.Fatal("movement lost unrelated or new work", pending)
	}
}
