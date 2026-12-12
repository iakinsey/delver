package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSpineQueueUsesExistingWorkersAndReplaysOutbox(t *testing.T) {
	policy, root := pageQueueFixture(t)
	opts := ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(context.Background(), root+"/spine", opts, []*Core{NewCore(), NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	var requests []message.FetcherRequest
	for i := 0; i < 40; i++ {
		requests = append(requests, message.FetcherRequest{URI: fmt.Sprintf("http://site%d.test/%d", i%8, i)})
	}
	if n, err := q.Discover(context.Background(), requests, false); err != nil || n != 40 {
		t.Fatal(n, err)
	}
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	first := readyGet(t, q.ReadyQueue)
	var request message.FetcherRequest
	if err := json.Unmarshal(first.Message, &request); err != nil {
		t.Fatal(err)
	}
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: request, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SaveOutputs(first, []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	found := false
	for i := 0; i < 40; i++ {
		m := readyGet(t, q.ReadyQueue)
		if seen[m.ID] {
			t.Fatal("duplicate replay", m.ID)
		}
		seen[m.ID] = true
		outputs, saved, err := q.LoadOutputs(m)
		if err != nil {
			t.Fatal(err)
		}
		if m.ID == first.ID {
			found = true
			if !saved || len(outputs) != 1 || outputs[0].ID != output.ID {
				t.Fatal("cached output lost", saved, len(outputs))
			}
		}
		if err = q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	}
	if !found {
		t.Fatal("unfinished delivery lost")
	}
	counts, err := q.Counts()
	if err != nil || counts["pending"] != 0 || counts["leased"] != 0 || counts["completed"] != 40 {
		t.Fatal(counts, err)
	}
}

func TestSpineQueueTerminalFailureRecoversThroughExistingQueueInterface(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", strategy, restart), func(t *testing.T) {
				policy, root := pageQueueFixture(t)
				options := ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 8, MaxAttempts: 1, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy}
				open := func() *PagedQueue {
					q, err := OpenSpineCaptureQueue(context.Background(), root+"/spine", options, []*Core{NewCore()})
					if err != nil {
						t.Fatal(err)
					}
					return q
				}
				q := open()
				defer func() { q.Close() }()
				if n, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://site.test/failed"}}, false); err != nil || n != 1 {
					t.Fatal(n, err)
				}
				if err := q.Start(); err != nil {
					t.Fatal(err)
				}
				original := readyGet(t, q.ReadyQueue)
				if err := q.EndTransaction(original, false); err != nil {
					t.Fatal(err)
				}
				rows, err := q.Failed(0, 10)
				if err != nil || len(rows) != 1 {
					t.Fatal(rows, err)
				}
				id := rows[0].ID
				if restart {
					if err = q.Close(); err != nil {
						t.Fatal(err)
					}
					q = open()
				}
				if err = q.Recover(id, false); err != nil {
					t.Fatal(err)
				}
				if restart {
					if err = q.Start(); err != nil {
						t.Fatal(err)
					}
				}
				recovered := readyGet(t, q.ReadyQueue)
				if recovered.ID != original.ID {
					t.Fatal("resume changed message identity", original.ID, recovered.ID)
				}
				if err = q.EndTransaction(recovered, true); err != nil {
					t.Fatal(err)
				}
				counts, err := q.Counts()
				if err != nil || counts["pending"] != 0 || counts["failed"] != 0 || counts["completed"] != 1 {
					t.Fatal(counts, err)
				}
			})
		}
	}
}
