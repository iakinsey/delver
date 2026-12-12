package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeHTTPRetryCommitsWithOutputsAndReplayCannotDuplicate(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	s.clockNow = func() time.Time { return time.Unix(100, 0).Add(10 * time.Millisecond) }
	settings := nativeRetryFixture()
	if err = s.ConfigureHTTPRetries(ctx, settings); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://retry.test/", Origin: "http://retry.test", Site: "retry.test", Depth: 4, Hops: 2, Repeated: true, Source: "http://source.test/"}
	pages, err := s.Append(ctx, "input", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: "request"}, HTTPCode: 503, Retryable: true, FailureClass: "http_5xx", Timestamp: 100, ElapsedTimeMs: 10}
	out, err := types.NewMessage(response, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	b := &SpinePageBackend{Store: s}
	for replay := 0; replay < 2; replay++ {
		if err = b.SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
			t.Fatal(err)
		}
	}
	if p, _, _, _ := s.Counts(); p != 2 {
		t.Fatal("retry was lost or duplicated", p)
	}
	retrySequence := s.view.Load().Next - 1
	frame, err := s.Frame(ctx, retrySequence)
	if err != nil || len(frame.Work) != 1 {
		t.Fatal(frame, err)
	}
	retry := frame.Work[0]
	if !retry.Retry || !retry.Repeated || retry.Depth != 4 || retry.Hops != 2 || retry.Source != work.Source || retry.ReadyAt != time.Unix(100, 0).Add(1010*time.Millisecond).UnixNano() {
		t.Fatal("retry metadata changed", retry)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b = &SpinePageBackend{Store: s}
	if err = b.SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	if p, _, _, _ := s.Counts(); p != 2 {
		t.Fatal("restart replay duplicated retry", p)
	}
	for _, sequence := range []uint64{pages[0].Sequence, retrySequence} {
		if err = s.Complete(ctx, sequence, []int{0}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeHTTPRetrySaveCrashBoundariesRecoverWithoutLostOrDuplicateWork(t *testing.T) {
	for _, afterSync := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSync), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			path := filepath.Join(root, "native")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			settings := nativeRetryFixture()
			if err = s.ConfigureHTTPRetries(ctx, settings); err != nil {
				t.Fatal(err)
			}
			s.clockNow = func() time.Time { return time.Unix(100, 0).Add(900 * time.Millisecond) }
			work := Work{URL: "http://retry.test/", Origin: "http://retry.test", Site: "retry.test"}
			pages, err := s.Append(ctx, "input", []Work{work})
			if err != nil {
				t.Fatal(err)
			}
			out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: "request"}, HTTPCode: 503, Retryable: true, FailureClass: "http_5xx", Timestamp: 100}, types.FetcherResponseType)
			if err != nil {
				t.Fatal(err)
			}
			fault := errors.New("synthetic output-save crash")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterSync {
					if e := batch.Commit(pebble.Sync); e != nil {
						return e
					}
				}
				return fault
			}
			if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); !errors.Is(err, fault) {
				t.Fatal(err)
			}
			s.Close()
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			s.clockNow = func() time.Time { return time.Unix(200, 0) }
			want := uint64(1)
			if afterSync {
				want = 2
			}
			if pending, _, _, _ := s.Counts(); pending != want {
				t.Fatal("recovered wrong durable boundary", pending, want)
			}
			for replay := 0; replay < 2; replay++ {
				if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
					t.Fatal(err)
				}
			}
			if pending, _, _, _ := s.Counts(); pending != 2 {
				t.Fatal("retry replay lost or duplicated work", pending)
			}
			frame, err := s.Frame(ctx, s.view.Load().Next-1)
			if err != nil {
				t.Fatal(err)
			}
			minimum := time.Unix(201, 0).UnixNano()
			if afterSync {
				minimum = time.Unix(100, 0).Add(1900 * time.Millisecond).UnixNano()
			}
			if len(frame.Work) != 1 || frame.Work[0].ReadyAt != minimum {
				t.Fatal("retry deadline was moved by replay or rounded response clock", frame, minimum)
			}
		})
	}
}
