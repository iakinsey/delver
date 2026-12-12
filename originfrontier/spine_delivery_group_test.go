package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSpineWaitingDeliveryOutputsShareSyncAndRecoverAtomically(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			work := make([]Work, 8)
			for i := range work {
				work[i] = Work{URL: fmt.Sprintf("http://site.test/%d", i), Origin: "http://site.test", Site: "site.test"}
			}
			pages, err := s.Append(ctx, "input", work)
			if err != nil {
				t.Fatal(err)
			}
			seq := int64(pages[0].Sequence)
			backend := &SpinePageBackend{Store: s}
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			held := make(chan spineResult, 1)
			go func() {
				held <- s.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
			}()
			<-entered
			syncing, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			finishSync := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishSync()
			failure := errors.New("controlled delivery group sync failure")
			commits := 0
			s.commitBatch = func(b *pebble.Batch) error {
				commits++
				if commits == 2 {
					close(syncing)
					<-finish
					if fail {
						return failure
					}
				}
				return b.Commit(pebble.Sync)
			}
			done := make(chan error, len(work))
			for i := range work {
				go func(i int) {
					output, e := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[i].URL}, HTTPCode: 200, Success: true}, types.FetcherResponseType)
					if e == nil {
						e = backend.SaveDelivery(ctx, seq, i, fmt.Sprintf("delivery-%d", i), []types.Message{output})
					}
					done <- e
				}(i)
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(s.writes) != len(work) {
				if time.Now().After(deadline) {
					t.Fatal("delivery writes did not reach owner")
				}
				time.Sleep(time.Millisecond)
			}
			unblock()
			if r := <-held; r.err != nil {
				t.Fatal(r.err)
			}
			<-syncing
			before, e := backend.FrameDeliveries(ctx, seq)
			if e != nil || len(before) != 0 {
				t.Fatal("uncommitted outputs visible", before, e)
			}
			select {
			case <-done:
				t.Fatal("delivery acknowledged before durable commit")
			default:
			}
			finishSync()
			for range work {
				e := <-done
				if fail && !errors.Is(e, failure) || !fail && e != nil {
					t.Fatal(e)
				}
			}
			if commits != 2 {
				t.Fatal("waiting delivery outputs used separate syncs", commits)
			}
			if !fail && s.deliveryGroupMembers.Load() != 7 {
				t.Fatal(s.WriteMetrics())
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			backend.Store = s
			saved, e := backend.FrameDeliveries(ctx, seq)
			expected := 8
			if fail {
				expected = 0
			}
			if e != nil || len(saved) != expected {
				t.Fatal("restart changed committed outputs", len(saved), expected, e)
			}
			for slot, row := range saved {
				if !row.Saved || row.MessageID != fmt.Sprintf("delivery-%d", slot) || len(row.Outputs) != 1 {
					t.Fatal(slot, row)
				}
			}
			if !fail {
				if err = backend.RetryDelivery(ctx, seq, 0, "delivery-0", 2); err != nil {
					t.Fatal(err)
				}
				saved, e = backend.FrameDeliveries(ctx, seq)
				if e != nil || !saved[0].Saved || saved[0].Attempts != 2 {
					t.Fatal(saved, e)
				}
				if err = backend.SaveDelivery(ctx, seq, 0, "conflicting-delivery", nil); err == nil {
					t.Fatal("conflicting delivery identity accepted")
				}
			}
		})
	}
}

func TestSpineSameSlotSaveAndRetryKeepSeparateCommittedTurns(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pages, err := s.Append(ctx, "input", []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}})
	if err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	seq := int64(pages[0].Sequence)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	held := make(chan spineResult, 1)
	go func() {
		held <- s.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
	}()
	<-entered
	before := s.syncCommits.Load()
	done := make(chan error, 2)
	go func() { done <- backend.SaveDelivery(ctx, seq, 0, "delivery", nil) }()
	wait := func(n int) {
		deadline := time.Now().Add(3 * time.Second)
		for len(s.writes) != n {
			if time.Now().After(deadline) {
				t.Fatal("delivery mutation did not queue", n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait(1)
	go func() { done <- backend.RetryDelivery(ctx, seq, 0, "delivery", 2) }()
	wait(2)
	unblock()
	if result := <-held; result.err != nil {
		t.Fatal(result.err)
	}
	for i := 0; i < 2; i++ {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	saved, err := backend.FrameDeliveries(ctx, seq)
	if err != nil || !saved[0].Saved || saved[0].Attempts != 2 {
		t.Fatal("retry lost earlier durable output state", saved, err)
	}
	if s.syncCommits.Load()-before != 3 {
		t.Fatal("same-key mutations shared an uncommitted read", s.syncCommits.Load()-before)
	}
}
