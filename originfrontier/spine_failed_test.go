package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSpineFailedDeliveryRestartRecoveryAndRecrawl(t *testing.T) {
	for _, recrawl := range []bool{false, true} {
		t.Run(map[bool]string{false: "resume", true: "recrawl"}[recrawl], func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			backend := &SpinePageBackend{Store: s}
			work := []Work{{URL: "http://site.test/failed", Origin: "http://site.test", Site: "site.test", Extra: "original-payload", RequestID: "original-request"}, {URL: "http://site.test/other", Origin: "http://site.test", Site: "site.test"}}
			pages, err := s.Append(ctx, "input", work)
			if err != nil {
				t.Fatal(err)
			}
			seq := int64(pages[0].Sequence)
			output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[0].URL}, HTTPCode: 503}, types.FetcherResponseType)
			if err != nil {
				t.Fatal(err)
			}
			if err = backend.SaveDelivery(ctx, seq, 0, "delivery", []types.Message{output}); err != nil {
				t.Fatal(err)
			}
			saved, err := backend.FrameDeliveries(ctx, seq)
			if err != nil {
				t.Fatal(err)
			}
			if err = backend.RetryDelivery(ctx, seq, 0, "delivery", 2); err != nil {
				t.Fatal(err)
			}
			actorWork := work[0]
			actorWork.Extra = "transient-actor-wrapper"
			if err = backend.FailDelivery(ctx, seq, 0, "delivery", actorWork, 3); err != nil {
				t.Fatal(err)
			}
			before := s.writesCount.Load()
			if err = backend.FailDelivery(ctx, seq, 0, "delivery", actorWork, 3); err != nil {
				t.Fatal(err)
			}
			if s.writesCount.Load() != before {
				t.Fatal("terminal replay issued another transaction")
			}
			if err = backend.FailDelivery(ctx, seq, 0, "different", actorWork, 3); err == nil {
				t.Fatal("conflicting terminal identity accepted")
			}
			counts, err := backend.Counters(ctx)
			if err != nil || counts["pending"] != 1 || counts["failed"] != 1 || counts["completed"] != 0 {
				t.Fatal(counts, err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			backend.Store = s
			rows, err := backend.Failed(ctx, 0, 10)
			if err != nil || len(rows) != 1 || rows[0].Attempts != 3 || rows[0].MessageID != "delivery" {
				t.Fatal(rows, err)
			}
			if err = backend.RecoverFailed(ctx, seq, 0, recrawl); err != nil {
				t.Fatal(err)
			}
			before = s.writesCount.Load()
			if err = backend.RecoverFailed(ctx, seq, 0, recrawl); err != nil {
				t.Fatal(err)
			}
			if s.writesCount.Load() != before {
				t.Fatal("recovery replay duplicated work")
			}
			if err = backend.RecoverFailed(ctx, seq, 0, !recrawl); err == nil {
				t.Fatal("conflicting recovery mode accepted")
			}
			counts, err = backend.Counters(ctx)
			if err != nil || counts["pending"] != 2 || counts["failed"] != 0 || counts["completed"] != 0 {
				t.Fatal(counts, err)
			}
			frame, err := backend.Frame(ctx, seq+1)
			if err != nil || len(frame.Work) != 1 {
				t.Fatal(err)
			}
			recovered := frame.Work[0]
			if recovered.Extra != "original-payload" || recovered.QueueAttempts != 0 || recovered.LastError != "" {
				t.Fatal("recovery used transient delivery state", recovered)
			}
			states, err := backend.FrameDeliveries(ctx, seq+1)
			if err != nil {
				t.Fatal(err)
			}
			if recrawl {
				if recovered.MessageID == "delivery" || recovered.RequestID == "original-request" || states[0].Saved || len(states[0].Outputs) != 0 {
					t.Fatal("recrawl reused old delivery")
				}
			} else {
				if recovered.MessageID != "delivery" || recovered.RequestID != "original-request" || !states[0].Saved || !reflect.DeepEqual(states[0].Outputs, saved[0].Outputs) {
					t.Fatal("resume lost saved outbox")
				}
			}
			if rows, err = backend.Failed(ctx, 0, 10); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
		})
	}
}

func TestSpineFailureAndRecoverySyncErrorsLeaveOriginalState(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	b := &SpinePageBackend{Store: s}
	work := Work{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}
	pages, err := s.Append(ctx, "input", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	failure := errors.New("controlled failed-record sync failure")
	s.commitBatch = func(*pebble.Batch) error { return failure }
	if err = b.FailDelivery(ctx, seq, 0, "delivery", work, 2); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	counts, err := b.Counters(ctx)
	if err != nil || counts["pending"] != 1 || counts["failed"] != 0 {
		t.Fatal(counts, err)
	}
	if err = b.FailDelivery(ctx, seq, 0, "delivery", work, 2); err != nil {
		t.Fatal(err)
	}
	s.commitBatch = func(*pebble.Batch) error { return failure }
	if err = b.RecoverFailed(ctx, seq, 0, false); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	counts, err = b.Counters(ctx)
	if err != nil || counts["pending"] != 0 || counts["failed"] != 1 {
		t.Fatal(counts, err)
	}
	if err = b.RecoverFailed(ctx, seq, 0, false); err != nil {
		t.Fatal(err)
	}
	counts, err = b.Counters(ctx)
	if err != nil || counts["pending"] != 1 || counts["failed"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestSpineFailedRecoveryHonorsLateBlocksAndCancellation(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	work := Work{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}
	pages, err := s.Append(ctx, "input", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	if err = b.FailDelivery(ctx, seq, 0, "delivery", work, 2); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = b.RecoverFailed(cancelled, seq, 0, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = policy.Trigger(work.URL, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = b.RecoverFailed(ctx, seq, 0, false); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	counts, err := b.Counters(ctx)
	if err != nil || counts["pending"] != 0 || counts["failed"] != 1 {
		t.Fatal(counts, err)
	}
	// The on-disk failed state is metadata, not an actor wrapper or page body.
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	raw, c, err := view.reader.snapshot.Get(spineSlotKey('f', seq, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var row spineFailed
	if err = json.Unmarshal(raw, &row); err != nil || row.Work.URL != work.URL {
		t.Fatal(err)
	}
}

func TestNativeRetryAndTerminalInspectionPreserveBoundedFailureCause(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	b := &SpinePageBackend{Store: s}
	w := Work{URL: "http://failure.test/", Origin: "http://failure.test", Site: "failure.test"}
	pages, err := s.Append(ctx, "input", []Work{w})
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	cause := "response object: no such file or directory (https://login:password@source.test/page?api_key=private)"
	want := policy.FailureCause(cause)
	if err = b.retryDeliveryCause(ctx, seq, 0, "delivery", 1, cause); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	rows, err := b.FrameDeliveries(ctx, seq)
	if err != nil || rows[0].LastError != want || rows[0].Attempts != 1 {
		t.Fatal(rows, err)
	}
	w.LastError = cause
	if err = b.FailDelivery(ctx, seq, 0, "delivery", w, 2); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	failed, err := b.Failed(ctx, 0, 50)
	if err != nil || len(failed) != 1 || failed[0].Error != want {
		t.Fatal(failed, err)
	}
}
