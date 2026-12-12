package application

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/stretchr/testify/require"
)

func TestNativeReportTrapFilteringDoesNotOpenFrontier(t *testing.T) {
	ctx := context.Background()
	w, err := NewWorkspace(ctx, Options{DataDirectory: t.TempDir(), MaintenanceOnly: true})
	require.NoError(t, err)
	defer w.Close()
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"https://fixture.test/"}
	created := createWorkspaceCrawl(t, w, d)
	cid := created["id"].(string)
	run := CrawlRun{ID: "native-report-only", Definition: d, FrontierBackend: OriginFrontierBackend, State: "stopped"}
	w.mu.Lock()
	r := w.records[cid]
	r.Runs = []CrawlRun{run}
	slot := w.slots[cid]
	w.mu.Unlock()
	root := w.runRoot(cid, run.ID)
	ledger, err := report.Open(savedRunReportPath(root, run), false)
	require.NoError(t, err)
	decision := trap.Decision{Site: "excluded.test", Reason: "repeated_structure_and_discovery_with_low_novelty"}
	require.NoError(t, ledger.ApplyTrapDecisions(ctx, []report.TrapUpdate{{Site: decision.Site, Decision: &decision}}))
	require.NoError(t, ledger.Close())
	raw, _ := json.Marshal(map[string]string{"run_id": run.ID})
	result, err := w.handleTraps(ctx, r, slot, "trap_decisions", raw)
	require.NoError(t, err)
	require.Equal(t, []frontier.TrapDecision{decision}, result)
	sites, err := w.reportTrapSites(ctx, r, slot, run.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"excluded.test"}, sites)
	_, err = os.Stat(filepath.Join(root, "origin-frontier"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(root, "frontier"))
	require.True(t, os.IsNotExist(err))
}
