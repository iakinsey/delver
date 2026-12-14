package originfrontier

import (
	"context"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/trap"
	"os"
	"path/filepath"
	"testing"
)

func TestPatternGroupsSkipHeldPrefixAndRetainSiblingAndState(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	batches := 8
	if os.Getenv("DELVER_NATIVE_MILLION") == "1" {
		base := os.Getenv("DELVER_VALIDATION_ROOT")
		if base == "" {
			t.Fatal("DELVER_VALIDATION_ROOT is required for persistent scale validation")
		}
		if e := os.MkdirAll(base, 0700); e != nil {
			t.Fatal(e)
		}
		var e error
		root, e = os.MkdirTemp(base, "held-prefix-")
		if e != nil {
			t.Fatal(e)
		}
		defer func() {
			if !t.Failed() {
				os.RemoveAll(root)
			}
		}()
		batches = 7813 // 1,000,064 pending URLs, all in one held pattern.
	}
	path := filepath.Join(root, "spine")
	open := func() *SpineStore {
		s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	defer func() { s.Close() }()
	// Legacy pages are rebuilt in bounded passes while the owning store is open.
	for batch := 0; batch < batches; batch++ {
		work := []Work{}
		for i := 0; i < 128; i++ {
			work = append(work, Work{URL: fmt.Sprintf("http://site.test/page/%d", batch*128+i), Origin: "http://site.test", Site: "site.test"})
		}
		if _, e := s.Append(ctx, fmt.Sprint(batch), work); e != nil {
			t.Fatal(e)
		}
	}
	sibling, e := s.Append(ctx, "sibling", []Work{{URL: "http://site.test/independent/article", Origin: "http://site.test", Site: "site.test", Depth: 10}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.enablePatternGroups(ctx); e != nil {
		t.Fatal(e)
	}
	passes := 0
	for {
		ready, e := s.buildPatternGroupsPass(ctx)
		if e != nil {
			t.Fatal(e)
		}
		passes++
		if ready {
			break
		}
	}
	if passes < batches {
		t.Fatal("migration exceeded bounded record count", passes)
	}
	pattern, _ := trap.Shape("http://site.test/page/1")
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		*v = setPatternHeld(*v, "http://site.test", pattern.Pattern, true)
		return nil
	}}).err; e != nil {
		t.Fatal(e)
	}
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive, TrapSurvey} {
		h, ok := s.Head("http://site.test", strategy)
		if !ok || h.Sequence != sibling[0].Sequence {
			t.Fatal("held prefix hid sibling", strategy, h, ok)
		}
	}
	pending, _, _, _ := s.Counts()
	if pending != uint64(batches*128+1) {
		t.Fatal("hold discarded URLs", pending)
	}
	if e = s.VerifyCounters(); e != nil {
		t.Fatal(e)
	}
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		*v = setPatternHeld(*v, "http://site.test", pattern.Pattern, false)
		return nil
	}}).err; e != nil {
		t.Fatal(e)
	}
	if h, ok := s.Head("http://site.test", BreadthFirst); !ok || h.Sequence == sibling[0].Sequence {
		t.Fatal("restoration did not restore order", h, ok)
	}
}

func TestSinglePatternIndexesShareImmutableOriginRoots(t *testing.T) {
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
	for i := 0; i < 20; i++ {
		if _, e = s.Append(ctx, fmt.Sprint(i), []Work{{URL: fmt.Sprintf("https://site.test/page/%d", i), Origin: "https://site.test", Site: "site.test", Depth: i % 3}}); e != nil {
			t.Fatal(e)
		}
	}
	before := s.view.Load()
	raw, ok := before.Origins.Get([]byte("https://site.test"))
	if !ok {
		t.Fatal("origin absent")
	}
	old := raw.(spineOrigin)
	shape, _ := trap.Shape("https://site.test/page/1")
	g := originPatternGroup(old, shape.Pattern)
	if g.Breadth != old.Breadth || g.Depth != old.Depth {
		t.Fatal("equivalent indexes retained duplicate roots")
	}
	if _, e = s.Append(ctx, "sibling", []Work{{URL: "https://site.test/independent", Origin: "https://site.test", Site: "site.test", Depth: 10}}); e != nil {
		t.Fatal(e)
	}
	if old.Breadth.Len() != 20 || g.Breadth.Len() != 20 {
		t.Fatal("new insertion mutated a retained reader")
	}
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		*v = setPatternHeld(*v, "https://site.test", shape.Pattern, true)
		return nil
	}}).err; e != nil {
		t.Fatal(e)
	}
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive, TrapSurvey} {
		head, ok := s.Head("https://site.test", strategy)
		if !ok || head.Depth != 10 {
			t.Fatal("shared index hold hid independent sibling", strategy, head, ok)
		}
	}
	if e = s.VerifyCounters(); e != nil {
		t.Fatal(e)
	}
}

func TestPatternAutomaticTogglePreservesIndependentSurveyBudgetHold(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.enablePatternGroups(ctx); e != nil {
		t.Fatal(e)
	}
	if e = s.setSurveyMode(ctx, true, "epoch-one"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Append(ctx, "work", []Work{
		{URL: "http://site.test/page/1", Origin: "http://site.test", Site: "site.test"},
		{URL: "http://site.test/probe/1", Origin: "http://site.test", Site: "site.test"},
		{URL: "http://site.test/article", Origin: "http://site.test", Site: "site.test", Depth: 10},
	}); e != nil {
		t.Fatal(e)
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
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		*v = setPatternHeld(*v, "http://site.test", "/page/{number}", true)
		*v = setSurveyPatternHeld(*v, "http://site.test", "/probe/{number}", true)
		return nil
	}}).err; e != nil {
		t.Fatal(e)
	}
	if h, ok := s.Head("http://site.test", BreadthFirst); !ok || h.Depth != 10 {
		t.Fatal("holds failed", h, ok)
	}
	if e = s.setPatternEnforcement(ctx, false); e != nil {
		t.Fatal(e)
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := v.Origins.Get([]byte("http://site.test"))
	o := raw.(spineOrigin)
	if o.EligibleBreadth.Len() != 2 {
		v.reader.release()
		t.Fatal("automatic toggle changed survey enforcement", o.EligibleBreadth.Len())
	}
	v.reader.release()
	if e = s.setSurveyMode(ctx, true, "epoch-two"); e != nil {
		t.Fatal(e)
	}
	v, e = s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	raw, _ = v.Origins.Get([]byte("http://site.test"))
	o = raw.(spineOrigin)
	if o.EligibleBreadth.Len() != 3 || originPatternGroup(o, "/probe/{number}").SurveyHeld {
		t.Fatal("new budget generation retained an expired hold", o.EligibleBreadth.Len())
	}
}
