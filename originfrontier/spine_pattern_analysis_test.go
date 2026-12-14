package originfrontier

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"testing"
)

func TestNativePatternSuppressionRestartsAndExemptsWithoutLosingSibling(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	open := func() *SpineStore {
		s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	defer func() { s.Close() }()
	if e := s.enablePatternGroups(ctx); e != nil {
		t.Fatal(e)
	}
	pages, e := s.Append(ctx, "pending", []Work{{URL: "https://site.test/page/99", Origin: "https://site.test", Site: "site.test"}, {URL: "https://site.test/article/independent", Origin: "https://site.test", Site: "site.test", Depth: 10}})
	if e != nil {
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
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	var finding trap.Finding
	for i := 0; i < 12; i++ {
		links := []string{}
		for j := 0; j < 8; j++ {
			links = append(links, fmt.Sprintf("https://site.test/page/%d", j+20+i*10))
		}
		p, e := trap.BuildPageEvidence(fmt.Sprintf("https://site.test/page/%d", i), "", trap.Digest("harmless repeated content"), trap.HashVector{1, 2, 3}, links, true)
		if e != nil {
			t.Fatal(e)
		}
		finding, e = s.observePattern(ctx, fmt.Sprint(i), 10, p, settings)
		if e != nil {
			t.Fatal(e)
		}
	}
	if finding.Status != "suppressed" {
		t.Fatal(finding.Status, finding.Signals)
	}
	h, ok := s.Head("https://site.test", BreadthFirst)
	if !ok || h.Sequence != pages[0].Sequence || h.Depth != 10 {
		t.Fatal("held pattern hid sibling", h, ok)
	}
	s.Close()
	s = open()
	h, ok = s.Head("https://site.test", BreadthFirst)
	if !ok || h.Depth != 10 {
		t.Fatal("restart lost pattern hold", h, ok)
	}
	if e = s.SetTrapPatternExempt(ctx, "site.test", finding.ID, true); e != nil {
		t.Fatal(e)
	}
	h, ok = s.Head("https://site.test", BreadthFirst)
	if !ok || h.Depth != 0 {
		t.Fatal("exemption did not restore ordering", h, ok)
	}
	n, _, _, _ := s.Counts()
	if n != 2 {
		t.Fatal("suppression discarded pending URLs", n)
	}
	if e = s.SetTrapPatternExempt(ctx, "site.test", finding.ID, false); e != nil {
		t.Fatal(e)
	}
	if h, ok = s.Head("https://site.test", BreadthFirst); !ok || h.Depth != 10 {
		t.Fatal("re-enable did not re-evaluate retained evidence", h, ok)
	}
}
