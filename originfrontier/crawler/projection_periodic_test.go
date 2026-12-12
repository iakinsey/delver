package crawler

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
)

func TestPeriodicProjectionServicesAllOwnersWithoutDividingPollCadence(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	settings := next.LifecyclePolicy{RevisitAfter: time.Hour}
	path := filepath.Join(root, "queue")
	q, err := next.OpenSpineQueue(ctx, path, next.ReadyQueueOptions{Key: root, Strategy: next.BreadthFirst, MaxPending: 64, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	layout, err := next.ReadLayout(filepath.Join(path, "ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	for node, source := range sources {
		for n := 0; ; n++ {
			host := fmt.Sprintf("periodic-%d-%d.test", node, n)
			if layout.Owner(host) != node {
				continue
			}
			work := next.Work{URL: "http://" + host + "/", Origin: "http://" + host, Site: host}
			if err = source.Store.RecordTerminalForMaintenance(ctx, fmt.Sprint(node), work, time.Now().Add(-2*time.Hour), false, settings); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	p := &Projection{Queue: q}
	for turn := 0; turn < 8; turn++ {
		if _, err = p.OnMessageContext(ctx, types.Message{}); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 4 {
		t.Fatal("maintenance roles divided the periodic poll cadence", counts, err)
	}
}
