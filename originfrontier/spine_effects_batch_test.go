package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func batchEffect(id, uri string) NativeEffects {
	return NativeEffects{Identity: id, AccountURLs: true,
		Work:  []Work{{URL: uri, Origin: "http://site.test", Site: "site.test"}},
		Edges: []report.URL{{URI: uri, Origin: "http://source.test/"}}}
}

func TestNativeEffectsBatchOneSyncIndependentReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	first := batchEffect("source-part-one", "http://site.test/a")
	second := batchEffect("source-part-two", "http://site.test/a")
	before := s.syncCommits.Load()
	parts, err := s.CommitEffectsBatch(ctx, []NativeEffects{first, second})
	if err != nil || len(parts) != 2 || s.syncCommits.Load()-before != 1 {
		t.Fatal(parts, err, s.syncCommits.Load()-before)
	}
	if parts[0].Sequence == parts[1].Sequence {
		t.Fatal("different source parts lost independent identities")
	}
	// Sharing a commit must also share the transient accounting view, so two
	// source edges to the same URL do not increase its known count twice.
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 {
		t.Fatal(counts, err)
	}
	if _, err = s.CommitEffects(ctx, first); err != nil || s.syncCommits.Load()-before != 1 {
		t.Fatal("individual replay of a grouped part wrote again", err)
	}
	if err = s.Complete(ctx, parts[0].Pages[0], []int{0}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	before = s.syncCommits.Load()
	// Regrouping and reordering cannot create new receipt identities.
	if _, err = s.CommitEffectsBatch(ctx, []NativeEffects{second, first}); err != nil || s.syncCommits.Load() != before {
		t.Fatal("replay after reopen changed committed state", err)
	}
	if pending, completed, _, _ := s.Counts(); pending != 1 || completed != 1 {
		t.Fatal("completed part resurrected", pending, completed)
	}
	third := batchEffect("source-part-three", "http://site.test/b")
	if _, err = s.CommitEffectsBatch(ctx, []NativeEffects{first, third}); err != nil || s.syncCommits.Load()-before != 1 {
		t.Fatal("mixed old/new delivery failed", err)
	}
}

func TestNativeEffectsBatchRejectsChangedReplayAtomically(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := batchEffect("old", "http://site.test/a")
	if _, err = s.CommitEffects(ctx, old); err != nil {
		t.Fatal(err)
	}
	before := s.syncCommits.Load()
	old.Edges[0].Origin = "http://changed.test/"
	fresh := batchEffect("fresh", "http://site.test/b")
	if out, err := s.CommitEffectsBatch(ctx, []NativeEffects{fresh, old}); !errors.Is(err, errNativeEffectsReplay) || out != nil {
		t.Fatal("changed receipt was not rejected", out, err)
	}
	if s.syncCommits.Load() != before {
		t.Fatal("failed preparation synchronized partial work")
	}
	if pending, _, _, _ := s.Counts(); pending != 1 {
		t.Fatal("earlier part of rejected batch became visible", pending)
	}
	if found, err := s.hasEffect(ctx, fresh.Identity); err != nil || found {
		t.Fatal("rejected part left a receipt", found, err)
	}
}

func TestNativeEffectsBatchProtectionAndCommitFailureAreAtomic(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			first := batchEffect("first", "http://site.test/a")
			second := batchEffect("second", "http://site.test/b")
			failure := errors.New("controlled target sync failure")
			if blocked {
				second.Edges[0].Origin = "http://blocked.test/"
				if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
				failure = protection.ErrBlocked
			} else {
				s.commitBatch = func(*pebble.Batch) error { return failure }
			}
			if out, err := s.CommitEffectsBatch(ctx, []NativeEffects{first, second}); !errors.Is(err, failure) || out != nil {
				t.Fatal(out, err)
			}
			if pending, _, _, _ := s.Counts(); pending != 0 {
				t.Fatal("rejected target effects became runnable", pending)
			}
			rows, err := s.ReportEffects(ctx, 0, 128)
			if err != nil || len(rows) != 0 {
				t.Fatal("rejected target metadata was published", rows, err)
			}
		})
	}
}

func TestNativeEffectsBatchBounds(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := batchEffect("one", "http://site.test/a")
	for name, inputs := range map[string][]NativeEffects{"empty": nil, "duplicate": {a, a}} {
		t.Run(name, func(t *testing.T) {
			if _, err := s.CommitEffectsBatch(ctx, inputs); err == nil {
				t.Fatal("invalid batch accepted")
			}
		})
	}
	var inputs []NativeEffects
	for i := 0; i < 128; i++ {
		input := batchEffect(fmt.Sprint(i), fmt.Sprint("http://site.test/", i))
		if i == 0 {
			input.Work = append(input.Work, input.Work[0])
		}
		inputs = append(inputs, input)
	}
	if _, err = s.CommitEffectsBatch(ctx, inputs); err == nil {
		t.Fatal("aggregate work limit bypassed")
	}
	if s.syncCommits.Load() != 0 {
		t.Fatal("invalid batch performed a commit")
	}
}

func TestNativeEffectsBatchWaitsForSyncBeforePublishingOrAcknowledging(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	// Register after Close so a failed assertion cannot strand the owner.
	defer unblock()
	s.commitBatch = func(batch *pebble.Batch) error {
		close(entered)
		<-release
		return batch.Commit(pebble.Sync)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.CommitEffectsBatch(ctx, []NativeEffects{
			batchEffect("first", "http://site.test/a"),
			batchEffect("second", "http://site.test/b"),
		})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("batch never reached sync")
	}
	select {
	case err := <-done:
		t.Fatal("source could retire before target sync", err)
	default:
	}
	if pending, _, _, _ := s.Counts(); pending != 0 {
		t.Fatal("uncommitted target became selectable", pending)
	}
	rows, err := s.ReportEffects(ctx, 0, 128)
	if err != nil || len(rows) != 0 {
		t.Fatal("uncommitted report input became visible", rows, err)
	}
	unblock()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("batch did not acknowledge committed target")
	}
	if pending, _, _, _ := s.Counts(); pending != 2 {
		t.Fatal("committed target not published", pending)
	}
}
