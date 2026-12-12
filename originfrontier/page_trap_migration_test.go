package originfrontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
)

func TestLegacyTrapMigrationProjectsReplaysAndRestores(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err = q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	decisions := []frontier.TrapDecision{
		{Site: "gateway.test", Family: "stored-family", Reason: "duplicate_gateway_structure_and_destination", At: time.Unix(10, 0), Sites: 3, Settings: trap.Default(), Gateway: &frontier.GatewayCluster{Destination: "https://destination.test/", Members: 3}},
		{Site: "exempt.test", Family: "stored-family", Reason: "repeated_structure_and_discovery_with_low_novelty", At: time.Unix(10, 0), Sites: 3, Settings: trap.Default()},
	}
	if err = q.SetTrapAllowed(ctx, "exempt.test"); err != nil {
		t.Fatal(err)
	}
	for replay := 0; replay < 2; replay++ {
		if err = q.ImportLegacyTrapDecisions(ctx, decisions); err != nil {
			t.Fatal(err)
		}
	}
	drain := func() {
		t.Helper()
		for turn := 0; turn < 100; turn++ {
			debt, e := q.ProjectReports(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if debt == 0 {
				return
			}
		}
		t.Fatal("projection debt failed to drain")
	}
	owned, err := q.TrapDecisions(ctx)
	if err != nil || len(owned) != 1 || owned[0].Site != "gateway.test" {
		t.Fatal("owner inspection lost an unprojected migration decision", owned, err)
	}
	drain()
	rows, _, err := ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 1 || rows[0].Site != "gateway.test" || rows[0].Gateway.Destination != "https://destination.test/" {
		t.Fatal("migration projection mismatch", rows, err)
	}
	if blocked, e := q.TrapSiteBlocked(ctx, "https://gateway.test/"); e != nil || !blocked {
		t.Fatal("lost legacy exclusion", blocked, e)
	}
	if blocked, e := q.TrapSiteBlocked(ctx, "https://exempt.test/"); e != nil || blocked {
		t.Fatal("lost legacy exemption", blocked, e)
	}
	if err = q.SetTrapAllowed(ctx, "gateway.test"); err != nil {
		t.Fatal(err)
	}
	owned, err = q.TrapDecisions(ctx)
	if err != nil || len(owned) != 0 {
		t.Fatal("owner inspection retained an already restored exclusion", owned, err)
	}
	drain()
	rows, _, err = ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 0 {
		t.Fatal("restore retained report exclusion", rows, err)
	}
	if err = q.ImportLegacyTrapDecisions(ctx, decisions); err != nil {
		t.Fatal(err)
	}
	if blocked, e := q.TrapSiteBlocked(ctx, "https://gateway.test/"); e != nil || blocked {
		t.Fatal("replayed import defeated restore", blocked, e)
	}
}
