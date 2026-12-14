package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"testing"
)

func TestPatternConfirmedDuringMigrationActivatesWithoutAnotherFetch(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.Append(ctx, "legacy", []Work{{URL: "https://site.test/page/99", Origin: "https://site.test", Site: "site.test"}, {URL: "https://site.test/article", Origin: "https://site.test", Site: "site.test", Depth: 10}}); e != nil {
		t.Fatal(e)
	}
	if e = s.enablePatternGroups(ctx); e != nil {
		t.Fatal(e)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	var f trap.Finding
	for i := 0; i < 12; i++ {
		links := []string{}
		for j := 0; j < 8; j++ {
			links = append(links, fmt.Sprintf("https://site.test/page/%d", 100+i*10+j))
		}
		p, e := trap.BuildPageEvidence(fmt.Sprintf("https://site.test/page/%d", i), "", trap.Digest("harmless shared content"), trap.HashVector{1, 2, 3}, links, true)
		if e != nil {
			t.Fatal(e)
		}
		f, e = s.observePattern(ctx, fmt.Sprint(i), int64(i+1), p, settings)
		if e != nil {
			t.Fatal(e)
		}
	}
	if f.Status != "confirmed" {
		t.Fatal("unexpected pre-migration classification", f.Status)
	}
	for {
		ready, e := s.buildPatternGroupsPass(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if ready {
			break
		}
	}
	for {
		worked, e := s.reconcilePatternHoldsPass(ctx, settings)
		if e != nil {
			t.Fatal(e)
		}
		if !worked {
			break
		}
	}
	if h, ok := s.Head("https://site.test", BreadthFirst); !ok || h.Depth != 10 {
		t.Fatal("confirmed hold required another fetch", h, ok)
	}
	settings.Automatic = false
	if e = s.setPatternEnforcement(ctx, false); e != nil {
		t.Fatal(e)
	}
	for {
		worked, e := s.reconcilePatternHoldsPass(ctx, settings)
		if e != nil {
			t.Fatal(e)
		}
		if !worked {
			break
		}
	}
	if h, ok := s.Head("https://site.test", BreadthFirst); !ok || h.Depth != 0 {
		t.Fatal("observe-only did not restore pending work", h, ok)
	}
	n, _, _, _ := s.Counts()
	if n != 2 {
		t.Fatal("reconciliation discarded pending URLs", n)
	}
}

func TestBlockedReconciliationDoesNotPersistProtectedSeekKeysOrSpinWrites(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.enablePatternGroups(ctx); e != nil {
		t.Fatal(e)
	}
	if ready, e := s.buildPatternGroupsPass(ctx); e != nil || !ready {
		t.Fatal(ready, e)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	for i := 0; i < 8; i++ {
		p, e := trap.BuildPageEvidence(fmt.Sprintf("https://blocked.test/document-%d", i), "", trap.Digest("harmless"), trap.HashVector{1, 2, 3}, nil, true)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.observePattern(ctx, fmt.Sprint(i), 1, p, settings); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	if _, e = s.reconcilePatternHoldsPass(ctx, settings); e != nil {
		t.Fatal(e)
	}
	if worked, e := s.reconcilePatternHoldsPass(ctx, settings); e != nil || worked {
		t.Fatal("blocked-only metadata generated repeated maintenance commits", worked, e)
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	raw, e := s.preparedURLValue(v, spineEvidenceKey([]byte("trap/pattern-reconcile")))
	if e != nil {
		t.Fatal(e)
	}
	var state patternReconcileState
	if e = json.Unmarshal(raw, &state); e != nil || len(state.After) != 0 || state.Complete {
		t.Fatal("protected cursor persisted or cleanup incorrectly declared complete", state, e)
	}
}
