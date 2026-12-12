package originfrontier

import (
	"context"
	"testing"
	"time"
)

func TestFiniteDedupConsultsAuthoritativeExpiryDespiteWarmCompletedHint(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour}
	q.options.Lifecycle = &settings
	store := q.backends[0].(*SpinePageBackend).Store
	if err := store.ConfigureLifecycle(ctx, settings); err != nil {
		t.Fatal(err)
	}
	w := Work{URL: "http://receipt-site-0.test/page/0", Origin: "http://receipt-site-0.test", Site: "receipt-site-0.test"}
	at := time.Unix(100, 0)
	if err := store.RecordTerminalForMaintenance(ctx, "terminal", w, at, false, settings); err != nil {
		t.Fatal(err)
	}
	if err := q.RememberVisits(ctx, []string{w.URL}); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		got := q.filterPageDiscoveries(ctx, 0, []readyCommand{{work: w}})
		if got.err != nil || len(got.puts) != want {
			t.Fatal("incorrect finite dedup eligibility", len(got.puts), want, got.err)
		}
	}
	check(0)
	rows, err := store.TerminalMaintenance(ctx, 'u', at.Add(3*time.Hour), 128)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if err = store.ExpireTerminal(ctx, 'u', rows[0], at.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(1)
	rows, err = store.TerminalMaintenance(ctx, 'd', at.Add(3*time.Hour), 128)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if err = store.ExpireTerminal(ctx, 'd', rows[0], at.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(1)
	// Changing to permanent dedup disables expiry eligibility immediately; report
	// accounting remains intact even when scheduling details have expired.
	q.options.Lifecycle = &LifecyclePolicy{}
	check(0)
}
