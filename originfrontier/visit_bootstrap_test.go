package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestHistoricalHintCannotOverwriteNewerPendingPath(t *testing.T) {
	q, _ := parallelRoutingQueue(t)
	ctx := context.Background()
	host := routingSiteForOwner(t, q, 0)
	w := Work{URL: "http://" + host + "/revisit", Site: host, Origin: "http://" + host, Depth: 10, Hops: 2, Repeated: true}
	if answer := q.owners[0].call(ctx, readyCommand{kind: "remember_pending", puts: []readyCommand{{work: w}}}); answer.err != nil {
		t.Fatal(answer.err)
	}
	for _, warm := range []func(context.Context, []string) error{q.RememberVisits, q.warmHistoricalVisits} {
		if err := warm(ctx, []string{w.URL}); err != nil {
			t.Fatal(err)
		}
		w.Depth, w.Repeated = 1, false
		answer := q.owners[0].call(ctx, readyCommand{kind: "filter", puts: []readyCommand{{work: w}}})
		if answer.err != nil || len(answer.puts) != 1 || !answer.puts[0].persisted {
			t.Fatal("historical hint suppressed a pending path/provenance improvement", answer)
		}
	}
}

func TestHistoricalHintCannotRecreatePurgedFingerprint(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		q.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); ledger.Close() })
	if err := q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	host := routingSiteForOwner(t, q, 0)
	uri := "http://" + host + "/visited"
	put := readyCommand{work: Work{URL: uri, Site: host, Origin: "http://" + host}}
	if err := q.RememberVisits(ctx, []string{uri}); err != nil {
		t.Fatal(err)
	}
	if answer := q.owners[0].call(ctx, readyCommand{kind: "filter", puts: []readyCommand{put}}); answer.err != nil || len(answer.puts) != 0 {
		t.Fatal("fixture did not retain visited hint", answer)
	}
	if _, err := q.options.Policy.Trigger(uri, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err := q.PurgeMatching(ctx, func(raw string) bool { return raw == uri }); err != nil {
		t.Fatal(err)
	}
	if err := q.RememberVisits(ctx, []string{uri}); err != nil {
		t.Fatal(err)
	}
	if answer := q.owners[0].call(ctx, readyCommand{kind: "filter", puts: []readyCommand{put}}); answer.err != nil || len(answer.puts) != 1 {
		t.Fatal("late historical hint recreated a purged fingerprint", answer)
	}
	if n, err := q.Discover(ctx, []message.FetcherRequest{{URI: uri}}, false); err != nil || n != 0 {
		t.Fatal("blocked destination became eligible", n, err)
	}
}
