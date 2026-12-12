package queue

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

func preparedOutput(t *testing.T, q *fileQueue, action func(types.Message), sets ...[]types.Message) {
	t.Helper()
	if err := q.Put(types.Message{Message: json.RawMessage(`{"uri":"https://input.test/"}`)}, 0); err != nil {
		t.Fatal(err)
	}
	msg, err := q.next()
	if err != nil {
		t.Fatal(err)
	}
	q.putLock.Lock()
	done := make(chan error, 1)
	outputs := []types.Message{{ID: "stable-output", Message: json.RawMessage(`{"uri":"https://output.test/"}`)}}
	if len(sets) > 0 {
		outputs = sets[0]
	}
	go func() { done <- q.SaveOutputs(*msg, outputs) }()
	deadline := time.Now().Add(time.Second)
	prepared := false
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(q.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".outputs-") {
				raw, _ := os.ReadFile(filepath.Join(q.path, entry.Name()))
				prepared = json.Valid(raw)
			}
		}
		if prepared {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if prepared && action != nil {
		action(*msg)
	}
	q.putLock.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !prepared {
		t.Fatal("output preparation held the publication writer")
	}
}

func TestOutputReceiptPreparationDoesNotHoldPublicationWriter(t *testing.T) {
	q := testFileQueue(t)
	preparedOutput(t, q, nil)
}

func TestPreparedOutputReceiptCannotRecreateAcknowledgedDelivery(t *testing.T) {
	q := testFileQueue(t)
	var parent types.Message
	preparedOutput(t, q, func(msg types.Message) {
		parent = msg
		if err := os.Remove(strings.TrimSuffix(q.outputPath(msg), ".outputs")); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(q.outputPath(parent)); !os.IsNotExist(err) {
		t.Fatal("late receipt recreated completed delivery", err)
	}
}

func TestPreparedOutputReceiptHonorsLateParentBlock(t *testing.T) {
	q := testFileQueue(t)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	q.SetProtection(p)
	var parent types.Message
	preparedOutput(t, q, func(msg types.Message) {
		parent = msg
		_, err := p.Trigger("https://input.test/", "synthetic", "crawl", "run", 0)
		if err != protection.ErrBlocked {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(q.outputPath(parent)); !os.IsNotExist(err) {
		t.Fatal("blocked receipt published", err)
	}
	if err := q.PurgeMatching(context.Background(), protection.NewMatcher(nil, []protection.Target{{Site: "input.test"}}).Matches); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRemovesOnlyUnpublishedPrivateOrphans(t *testing.T) {
	q := testFileQueue(t)
	for _, name := range []string{"0-0-0-private.writing", ".outputs-1234"} {
		if err := os.WriteFile(filepath.Join(q.path, name), []byte(`{"partial":`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Put(types.Message{Message: json.RawMessage(`{}`)}, 0); err != nil {
		t.Fatal(err)
	}
	if err := q.Prepare(); err != nil {
		t.Fatal(err)
	}
	if q.Len() != 1 {
		t.Fatal("published work lost", q.Len())
	}
	entries, err := os.ReadDir(q.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if privateQueueFile(entry.Name()) {
			t.Fatal("private orphan remained", entry.Name())
		}
	}
}

func TestPreparedOutputReceiptRetainsAllowedChildrenAfterLateBlock(t *testing.T) {
	q := testFileQueue(t)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	q.SetProtection(p)
	var parent types.Message
	preparedOutput(t, q, func(msg types.Message) {
		parent = msg
		_, err := p.Trigger("https://blocked-child.test/", "synthetic", "crawl", "run", 0)
		if err != protection.ErrBlocked {
			t.Fatal(err)
		}
	}, []types.Message{
		{ID: "discarded", Message: json.RawMessage(`{"uri":"https://blocked-child.test/"}`)},
		{ID: "stable-allowed", Message: json.RawMessage(`{"uri":"https://allowed-child.test/"}`)},
	})
	outputs, found, err := q.LoadOutputs(parent)
	if err != nil || !found || len(outputs) != 1 || outputs[0].ID != "stable-allowed" {
		t.Fatal("allowed receipt identity lost", outputs, found, err)
	}
}

func TestPrivateCleanupWaitDoesNotHoldDispatchWriter(t *testing.T) {
	for _, verify := range []bool{false, true} {
		t.Run(map[bool]string{false: "purge", true: "verify"}[verify], func(t *testing.T) {
			q := testFileQueue(t)
			if err := q.Put(types.Message{Message: json.RawMessage(`{}`)}, 0); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(q.path, ".outputs-in-progress")
			q.preparation.RLock()
			held := true
			defer func() {
				if held {
					os.Remove(path)
					q.preparation.RUnlock()
				}
			}()
			if err := os.WriteFile(path, []byte(`{"partial":`), 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				if verify {
					done <- q.VerifyNoMatches(context.Background(), func(string) bool { return false })
				} else {
					done <- q.PurgeMatching(context.Background(), func(string) bool { return false })
				}
			}()
			pending := false
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				if !q.preparation.TryRLock() {
					pending = true
					break
				}
				q.preparation.RUnlock()
				time.Sleep(time.Millisecond)
			}
			if !pending {
				t.Fatal("cleanup did not join private preparation")
			}
			dispatch := make(chan error, 1)
			go func() { _, err := q.next(); dispatch <- err }()
			var dispatchErr error
			select {
			case dispatchErr = <-dispatch:
			case <-time.After(time.Second):
				dispatchErr = context.DeadlineExceeded
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			held = false
			q.preparation.RUnlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if dispatchErr != nil {
				t.Fatal("private cleanup wait blocked admitted work", dispatchErr)
			}
		})
	}
}
