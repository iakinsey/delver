package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeColdRefillKeepsEveryPendingURLWithinResidentBudget(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			store, policy, _ := originTestStore(t)
			works := make([]Work, 160)
			for i := range works {
				host := fmt.Sprintf("s%02d.test", i%20)
				works[i] = Work{URL: fmt.Sprintf("http://%s/%d", host, i), Origin: "http://" + host, Site: host, Depth: i % 11}
			}
			for start := 0; start < len(works); start += 128 {
				if _, err := store.Offer(context.Background(), works[start:min(start+128, len(works))]); err != nil {
					t.Fatal(err)
				}
			}
			q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: strategy, MaxPending: 8, ResidentHeads: true, Policy: policy, Stores: []originLedger{store}})
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			if err = q.Start(); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for len(seen) < len(works) {
				m := readyGet(t, q)
				var r message.FetcherRequest
				if err = json.Unmarshal(m.Message, &r); err != nil {
					t.Fatal(err)
				}
				if seen[r.URI] {
					t.Fatal("cold refill executed a completed URL twice", r.URI)
				}
				seen[r.URI] = true
				if err = q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
				c, err := q.Counts()
				if err != nil {
					t.Fatal(err)
				}
				if c["resident_pending"]+c["leased"] > 8 {
					t.Fatal("resident cache exceeded bound", c)
				}
			}
			c, err := q.Counts()
			if err != nil || c["pending"] != 0 || c["completed"] != 160 || q.Health() != "" {
				t.Fatal(c, err, q.Health())
			}
		})
	}
}
func TestColdPageCannotResurrectRowDeletedAfterRead(t *testing.T) {
	store, policy, _ := originTestStore(t)
	if _, err := store.Offer(context.Background(), []Work{{URL: "http://fixture.test/", Origin: "http://fixture.test", Site: "fixture.test"}}); err != nil {
		t.Fatal(err)
	}
	stale, err := store.ReadyPage(context.Background(), "http://fixture.test", BreadthFirst, 8)
	if err != nil || len(stale) != 1 {
		t.Fatal(stale, err)
	}
	q, err := NewReadyQueueRAM([]*Core{NewCore()}, ReadyQueueOptions{Key: t.Name(), Strategy: BreadthFirst, MaxPending: 8, Policy: policy, Stores: []originLedger{store}, ResidentHeads: true})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.RestorePage(context.Background(), 0, stale); err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	m := readyGet(t, q)
	if err = q.EndTransaction(m, true); err != nil {
		t.Fatal(err)
	}
	if err = q.RestorePage(context.Background(), 0, stale); err != nil {
		t.Fatal(err)
	}
	select {
	case <-q.GetChannel():
		t.Fatal("stale cold page resurrected completed work")
	case <-time.After(60 * time.Millisecond):
	}
	c, err := q.Counts()
	if err != nil || c["resident_pending"] != 0 || c["pending"] != 0 {
		t.Fatal(c, err)
	}
}

func TestNativeManifestRestartRecoversPendingAndSavedDeliveries(t *testing.T) {
	_, policy, _ := originTestStore(t)
	cores := []*Core{NewCore(), NewCore()}
	for i := 0; i < 32; i++ {
		host := fmt.Sprintf("native%d.test", i)
		_, err := cores[readyBucket(host, 2)].Add(Work{ID: uint64(i + 1), URL: "http://" + host + "/", Origin: "http://" + host, Site: host})
		if err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(t.TempDir(), "native")
	opts := ReadyQueueOptions{Key: t.Name(), Strategy: HostDiverse, MaxPending: 8, ResidentHeads: true, Policy: policy, CaptureDerived: true}
	q, err := OpenWorkbenchCaptureQueue(context.Background(), cores, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	_ = q.Start()
	first := readyGet(t, q)
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.SaveOutputs(first, []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenNativeQueue(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	_ = q.Start()
	found := false
	identities := map[string]bool{}
	for i := 0; i < 32; i++ {
		m := readyGet(t, q)
		if identities[m.ID] {
			t.Fatal("duplicate durable message after native restart")
		}
		identities[m.ID] = true
		saved, present, err := q.LoadOutputs(m)
		if err != nil {
			t.Fatal(err)
		}
		if m.ID == first.ID {
			if !present || len(saved) != 1 || saved[0].ID != output.ID {
				t.Fatal("saved delivery lost across native restart", present, saved)
			}
			found = true
		}
		if err = q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	}
	if !found {
		t.Fatal("unfinished input disappeared on native restart")
	}
	c, err := q.Counts()
	if err != nil || c["pending"] != 0 || c["completed"] != 32 {
		t.Fatal(c, err)
	}
}
