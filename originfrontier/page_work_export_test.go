package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func workExportFixture(t *testing.T, shards int) (*PagedQueue, []uint64) {
	t.Helper()
	q, _, _ := receiptExportFixture(t, shards)
	var sequences []uint64
	for node, backend := range q.backends {
		owned := backend.(*SpinePageBackend)
		host := routingSiteForOwner(t, q, node)
		work := make([]Work, 4)
		for slot := range work {
			work[slot] = Work{URL: fmt.Sprintf("http://%s/%d", host, slot), Origin: "http://" + host, Site: host, Depth: 5, Hops: 2, Repeated: true, ReadyAt: 1234, RequestID: fmt.Sprintf("request-%d-%d", node, slot)}
		}
		pages, err := owned.Store.Append(context.Background(), fmt.Sprintf("work-%d", node), work)
		if err != nil {
			t.Fatal(err)
		}
		sequence := pages[0].Sequence
		sequences = append(sequences, sequence)
		output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[0].URL}, HTTPCode: 503}, types.FetcherResponseType)
		if err != nil {
			t.Fatal(err)
		}
		for _, slot := range []int{0, 2} {
			id := fmt.Sprintf("delivery-%d-%d", node, slot)
			if err = owned.SaveDelivery(context.Background(), int64(sequence), slot, id, []types.Message{output}); err != nil {
				t.Fatal(err)
			}
			if err = owned.RetryDelivery(context.Background(), int64(sequence), slot, id, 3); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = owned.Complete(context.Background(), int64(sequence), []int{1}); err != nil {
			t.Fatal(err)
		}
		if err = owned.FailDelivery(context.Background(), int64(sequence), 2, fmt.Sprintf("delivery-%d-2", node), Work{}, 4); err != nil {
			t.Fatal(err)
		}
	}
	return q, sequences
}

func TestWorkExportReconstructsImplicitFailedRequestIdentity(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	backend := q.backends[0].(*SpinePageBackend)
	work := Work{URL: "http://failed-export.test/", Origin: "http://failed-export.test", Site: "failed-export.test"}
	event, err := backend.Append(ctx, "implicit-failure", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	input, err := pageWork(event, 0, q.owners[0].pageID)
	if err != nil {
		t.Fatal(err)
	}
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: types.UUID(input.RequestID)}, HTTPCode: 503}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = backend.SaveDelivery(ctx, event.Sequence, 0, input.MessageID, []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = backend.FailDelivery(ctx, event.Sequence, 0, input.MessageID, Work{}, 3); err != nil {
		t.Fatal(err)
	}
	reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, _, done, err := reader.Next(ctx, 128)
	if err != nil || !done || len(rows) != 1 {
		t.Fatal(rows, done, err)
	}
	if !rows[0].Failed || rows[0].Work.RequestID != input.RequestID || rows[0].Work.MessageID != input.MessageID || !rows[0].Saved {
		t.Fatal("failed delivery identity changed", rows[0])
	}
}

func TestWorkExportKeepsPendingRetriesOutboxAndFailuresAcrossShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			q, _ := workExportFixture(t, shards)
			ctx := context.Background()
			reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			var rows []ExportedWork
			for calls := 0; ; calls++ {
				batch, _, done, err := reader.Next(ctx, 1)
				if err != nil || len(batch) > 1 || calls > shards*10 {
					t.Fatal("unbounded or failed export", calls, len(batch), err)
				}
				rows = append(rows, batch...)
				if done {
					break
				}
			}
			if len(rows) != shards*3 {
				t.Fatal("pending work or failures lost", len(rows))
			}
			for node := 0; node < shards; node++ {
				pending, fresh, failed := rows[node*3], rows[node*3+1], rows[node*3+2]
				if pending.Slot != 0 || pending.Failed || !pending.Saved || len(pending.Outputs) != 1 || pending.Work.QueueAttempts != 3 || pending.Work.MessageID != fmt.Sprintf("delivery-%d-0", node) {
					t.Fatal("pending delivery changed", pending)
				}
				if fresh.Slot != 3 || fresh.Saved || fresh.Failed || fresh.Work.MessageID == "" {
					t.Fatal("fresh delivery changed", fresh)
				}
				if !failed.Failed || failed.Slot != 2 || failed.Work.QueueAttempts != 4 || !failed.Saved || len(failed.Outputs) != 1 {
					t.Fatal("failure resurrected as fresh work", failed)
				}
				for _, row := range []ExportedWork{pending, fresh, failed} {
					if row.Work.Depth != 5 || row.Work.Hops != 2 || !row.Work.Repeated || row.Work.ReadyAt != 1234 {
						t.Fatal("traversal or retry readiness changed", row)
					}
				}
			}
		})
	}
}

func TestWorkExportResumesWithoutPrefixReplay(t *testing.T) {
	q, _ := workExportFixture(t, 4)
	ctx := context.Background()
	reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
	if err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := reader.Next(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	var expected []ExportedWork
	for {
		rows, _, done, err := reader.Next(ctx, 128)
		if err != nil {
			t.Fatal(err)
		}
		expected = append(expected, rows...)
		if done {
			break
		}
	}
	reader.Close()
	resumed, err := q.OpenWorkExport(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	var got []ExportedWork
	for {
		rows, _, done, err := resumed.Next(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, rows...)
		if done {
			break
		}
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatal("resumed work changed or prefix replayed")
	}
}

func TestWorkExportRejectsChangedOutboxAndProtection(t *testing.T) {
	for _, mode := range []string{"outbox", "policy", "blocked-source", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			q, sequences := workExportFixture(t, 2)
			ctx := context.Background()
			frame, err := q.backends[0].Frame(ctx, int64(sequences[0]))
			if err != nil {
				t.Fatal(err)
			}
			victim := frame.Work[0].URL
			if mode == "blocked-source" {
				if _, err := q.options.Policy.Trigger(victim, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			}
			reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "outbox":
				if err := q.backends[0].RetryDelivery(ctx, int64(sequences[0]), 0, "delivery-0-0", 8); err != nil {
					t.Fatal(err)
				}
			case "policy":
				if _, err := q.options.Policy.Trigger(victim, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if rows, _, _, err := reader.Next(ctx, 128); err == nil || len(rows) != 0 {
				t.Fatal("mixed or protected source exported", len(rows), err)
			}
			if _, _, _, err := reader.Next(context.Background(), 1); !errors.Is(err, ErrClosed) {
				t.Fatal("failed export retained snapshot", err)
			}
		})
	}
}

func TestWorkExportRequiresDurableDiscoveriesToReachTheirOwner(t *testing.T) {
	q, _ := parallelRoutingQueue(t)
	ctx := context.Background()
	if err := q.EnableDedicatedRouting(); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	host := routingSiteForOwner(t, q, 1)
	work := Work{URL: "http://" + host + "/pending-source", Origin: "http://" + host, Site: host}
	input := NativeEffects{Identity: "pending-routing-export", Routing: &NativeRouting{Source: "http://" + routingSiteForOwner(t, q, 0) + "/", Parts: []RoutingPart{{Target: sources[1].Source, Work: []Work{work}}}}}
	if _, err := sources[0].Store.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	if reader, err := q.OpenWorkExport(ctx, WorkExportCursor{}); err == nil || !strings.Contains(err.Error(), "drain durable discovery routing") {
		if reader != nil {
			reader.Close()
		}
		t.Fatal("rollback omitted durable source discoveries", err)
	}
	for tries := 0; ; tries++ {
		debt, err := q.routeDiscoveryPass(ctx, sources)
		if err != nil || tries > 16 {
			t.Fatal("routing did not settle", debt, err)
		}
		if debt == 0 {
			break
		}
	}
	reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var rows []ExportedWork
	for {
		batch, _, done, err := reader.Next(ctx, 128)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, batch...)
		if done {
			break
		}
	}
	if len(rows) != 1 || rows[0].Work.URL != work.URL || rows[0].Shard != 1 {
		t.Fatal("routed discovery lost in rollback source", rows)
	}
}
