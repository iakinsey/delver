package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestRoutingReaderUsesRemainingBudgetWithoutSkippingHeads(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for group := 0; group < 4; group++ {
		routing := &NativeRouting{Source: "http://source.test/"}
		for part := 0; part < 8; part++ {
			p := RoutingPart{Target: "destination"}
			for item := 0; item < 10; item++ {
				uri := fmt.Sprintf("http://site.test/%d/%d/%d", group, part, item)
				p.Work = append(p.Work, Work{URL: uri, Origin: "http://site.test", Site: "site.test"})
				p.Edges = append(p.Edges, report.URL{URI: uri, Origin: routing.Source})
			}
			routing.Parts = append(routing.Parts, p)
		}
		if _, err := s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprint(group), Routing: routing}); err != nil {
			t.Fatal(err)
		}
	}
	before := s.routingPartsDecoded.Load()
	full, err := s.RoutingPartsForTarget(ctx, "destination", 0, 32)
	if err != nil || len(full) != 12 {
		t.Fatal("legacy bounded read changed", len(full), err)
	}
	fullDecoded := s.routingPartsDecoded.Load() - before
	before = s.routingPartsDecoded.Load()
	small, err := s.routingPartsForTargetBudget(ctx, "destination", 0, 32, 30, 30)
	decoded := s.routingPartsDecoded.Load() - before
	if err != nil || len(small) != 3 || decoded > 4 || decoded >= fullDecoded {
		t.Fatal("remaining budget did not bound lookahead", len(small), decoded, fullDecoded, err)
	}
	if small[0].Sequence != full[0].Sequence {
		t.Fatal("budget changed source ordering")
	}
	before = s.routingPartsDecoded.Load()
	tooSmall, err := s.routingPartsForTargetBudget(ctx, "destination", 0, 32, 9, 9)
	if err != nil || len(tooSmall) != 0 || s.routingPartsDecoded.Load()-before != 1 {
		t.Fatal("unfitting head was skipped or over-read", len(tooSmall), err)
	}
	again, err := s.routingPartsForTargetBudget(ctx, "destination", 0, 32, 30, 30)
	if err != nil || len(again) != 3 || again[0].Sequence != small[0].Sequence {
		t.Fatal("insufficient-budget read lost head", err)
	}
	deleted := small[2].Sequence
	if err := s.RetireRouting(ctx, []uint64{deleted}); err != nil {
		t.Fatal(err)
	}
	next, err := s.routingPartsForTargetBudget(ctx, "destination", deleted, 32, 30, 30)
	if err != nil || len(next) != 3 || next[0].Sequence <= deleted {
		t.Fatal("deleted seek cursor broke bounded read", len(next), err)
	}
	seeks := s.routingIndexSeeks.Load()
	if empty, err := s.routingPartsForTargetBudget(ctx, "destination", 0, 32, 0, 0); err != nil || len(empty) != 0 || s.routingIndexSeeks.Load() != seeks {
		t.Fatal("zero capacity performed storage work", err)
	}
}
