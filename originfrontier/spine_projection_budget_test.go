package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestSpineProjectionBudgetDoesNotDecodeUnusedSuffixOrAdvance(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for event := 0; event < 4; event++ {
		edges := make([]report.URL, 128)
		for i := range edges {
			edges[i].URI = fmt.Sprintf("https://fixture.test/%d/%d", event, i)
		}
		if _, err := s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprint(event), Edges: edges}); err != nil {
			t.Fatal(err)
		}
	}
	updates, through, err := s.readReportSourceBudget(ctx, 0, 128, 128, maximumPageEventBytes-(16<<10), false)
	if err != nil || len(updates) != 1 || through != 1 {
		t.Fatal("bounded prefix changed", len(updates), through, err)
	}
	if s.projectionDecodeAttempts.Load() != 1 || s.projectionDecodedRows.Load() != 128 {
		t.Fatal("decoded suffix outside whole-pass budget", s.WriteMetrics())
	}
	// A head that does not fit stays at its original source position.
	updates, through, err = s.readReportSourceBudget(ctx, 1, 128, 127, maximumPageEventBytes-(16<<10), false)
	if err != nil || len(updates) != 0 || through != 1 {
		t.Fatal("deferred head advanced source", len(updates), through, err)
	}
	attempts := s.projectionDecodeAttempts.Load()
	updates, through, err = s.readReportSourceBudget(ctx, 1, 128, 512, 1, false)
	if err != nil || len(updates) != 0 || through != 1 || s.projectionDecodeAttempts.Load() != attempts {
		t.Fatal("byte budget decoded or advanced an unfit head", len(updates), through, err)
	}
	// Neither read acknowledged anything. All four observations remain replayable.
	updates, through, err = s.ReadReportSource(ctx, 0, 128)
	if err != nil || len(updates) != 4 || through != 4 {
		t.Fatal("bounded read lost replayable input", len(updates), through, err)
	}
}
