package report

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

func TestTrapMetadataPurgeURLUsesNormalizedIdentity(t *testing.T) {
	ctx := context.Background()
	ledger, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	d := trap.Decision{Site: "gateway.test", Gateway: &trap.GatewayCluster{Destination: "https://destination.test/page", Representatives: []string{"https://destination.test/page", "https://unrelated.test/"}}}
	if err = ledger.ApplyTrapDecisions(ctx, []TrapUpdate{{Site: d.Site, Decision: &d}}); err != nil {
		t.Fatal(err)
	}
	if err = ledger.PurgeURL(ctx, "https://DESTINATION.test:443/page#fragment"); err != nil {
		t.Fatal(err)
	}
	rows, _, err := ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 1 || rows[0].Gateway.Destination != "" || len(rows[0].Gateway.Representatives) != 1 || rows[0].Gateway.Representatives[0] != "https://unrelated.test/" {
		t.Fatal(rows, err)
	}
}

func TestTrapProjectionSourceReplayPurgeAndLateBlock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	ledger, err := Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	ledger.SetProtection(policy)
	settings := trap.Default()
	decision := trap.Decision{Site: "allowed.test", Family: strings.Repeat("a", 64), At: time.Unix(10, 0), Reason: "synthetic", Settings: settings, Gateway: &trap.GatewayCluster{Destination: "https://blocked.test/page", Representatives: []string{"https://blocked.test/page", "https://allowed.test/"}}}
	update := SourceReport{Sequence: 1, Traps: []TrapUpdate{{Site: decision.Site, Decision: &decision}}}
	for n := 0; n < 2; n++ {
		if _, err = ledger.ApplyReportSource(ctx, "native-owner", 0, 1, []SourceReport{update}); err != nil {
			t.Fatal(err)
		}
	}
	rows, cursor, err := ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 1 || cursor != "allowed.test" {
		t.Fatal(rows, cursor, err)
	}
	// A remote reference is redacted immediately, before physical cleanup.
	if _, err = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	rows, _, err = ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 1 || rows[0].Gateway.Destination != "" || len(rows[0].Gateway.Representatives) != 1 {
		t.Fatal("blocked reference exposed before cleanup", rows, err)
	}
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	if err = ledger.purgeTrapDecisions(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = ledger.verifyTrapDecisions(ctx, match); err != nil {
		t.Fatal(err)
	}
	rows, _, err = ledger.ReadTrapDecisions(ctx, "", 128)
	if err != nil || len(rows) != 1 || rows[0].Gateway.Destination != "" || len(rows[0].Gateway.Representatives) != 1 {
		t.Fatal(rows, err)
	}
	if _, err = policy.Trigger("https://allowed.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	// New source progress may carry a late assessment, but must not recreate it.
	update.Sequence = 2
	if _, err = ledger.ApplyReportSource(ctx, "native-owner", 1, 2, []SourceReport{update}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = ledger.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trap_decisions`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
