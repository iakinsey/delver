package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func residentMailboxFixture(t *testing.T) (*WorkerStore, Owner, string, []StagedEvent) {
	t.Helper()
	s := workerStoreFixture(t, 1, 100, 100)
	requests := make([]message.FetcherRequest, 100)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("https://target-%d.test/path/%d", i%5, i%7), Origin: "https://source.example.test/", Depth: 8 - i%8, Hops: i % 3}
	}
	id := "mailbox-source"
	if err := s.StageDiscovery(context.Background(), id, requests); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(id))
	receipt := fmt.Sprintf("discovery/%x/%08d", sum, 0)
	owner, err := s.lab.manifest.RouteCanonicalSite("example.test")
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.lab.LoadStageChunk(context.Background(), owner, receipt)
	if err != nil || len(events) != 100 {
		t.Fatal(len(events), err)
	}
	return s, owner, receipt, events
}
func TestResidentMailboxGroupsByURLAndKeepsEverySourcePositionAndFIFO(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(events); i += 20 {
		operation := fmt.Sprintf("copy-%d", i)
		part := events[i : i+20]
		if err = m.Copy(ctx, operation, receipt, mailboxTestBucket(t, s), part); err != nil {
			t.Fatal(err)
		}
		if err = m.Copy(ctx, operation, receipt, mailboxTestBucket(t, s), part); err != nil {
			t.Fatal("idempotent source transfer", err)
		}
	}
	hints, err := m.Peek(1, 128, func(string) bool { return true })
	if err != nil || len(hints) != 5 {
		t.Fatal("not one head per ready origin", len(hints), err)
	}
	expected := map[int64][]StagedEvent{}
	for _, event := range events {
		expected[event.Target.ID] = append(expected[event.Target.ID], event)
	}
	totalNodes, totalVariants := 0, 0
	for _, hint := range hints {
		var origin residentMailOrigin
		raw, err := m.engine.Get(ctx, residentMailOriginKey(hint.Origin))
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw, &origin); err != nil {
			t.Fatal(err)
		}
		previous := int64(0)
		for id := origin.Head; id != 0; {
			totalNodes++
			if totalNodes > 35 {
				t.Fatal("origin FIFO cycle/duplicate membership")
			}
			raw, err = m.engine.Get(ctx, residentMailNodeKey(id))
			if err != nil {
				t.Fatal(err)
			}
			var node residentMailNode
			if err = json.Unmarshal(raw, &node); err != nil {
				t.Fatal(err)
			}
			if node.Previous != previous {
				t.Fatal("broken origin predecessor")
			}
			work := ResidentMailboxHint{ID: id, Origin: origin.Origin, Site: origin.Site}
			var after []byte
			var got []DeferredVariant
			for {
				page, next, err := m.Page(ctx, work, after, 2)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, page...)
				if len(page) < 2 {
					break
				}
				after = next
			}
			want := expected[id]
			if len(got) != len(want) || node.Count != uint64(len(want)) {
				t.Fatal("variant lost/replayed", len(got), len(want), node.Count)
			}
			for i, v := range got {
				if v.Receipt != receipt || v.Event.Position != want[i].Position || v.Event.Request.URI != "" || v.Event.Request.Origin != "" || v.Event.Source.ID != want[i].Source.ID {
					t.Fatal("source identity/position not retained compactly")
				}
			}
			totalVariants += len(got)
			previous = id
			id = node.Next
		}
		if origin.Tail != previous {
			t.Fatal("origin tail differs")
		}
	}
	if totalNodes != 35 || totalVariants != 100 {
		t.Fatal(totalNodes, totalVariants)
	}
	original, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(original) != 100 {
		t.Fatal("upstream retired before atomic handoff", len(original), err)
	}
	restored, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	hints, err = restored.Peek(1, 128, func(string) bool { return true })
	if err != nil || len(hints) != 5 {
		t.Fatal("ready origins not recoverable", len(hints), err)
	}
}
func TestResidentMailboxBoundedDirectoryRotationReachesUncachedOrigins(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i += 20 {
		if err = m.Copy(ctx, fmt.Sprint(i), receipt, mailboxTestBucket(t, s), events[i:i+20]); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		hints, err := m.Peek(1, 128, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		for _, hint := range hints {
			seen[hint.Origin] = true
		}
		if len(m.cache) > 2 {
			t.Fatal("head cache grew above shared bound")
		}
		if err = m.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 5 {
		t.Fatal("uncached ready origins starved", len(seen))
	}
	if _, err = m.Peek(2, 128, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	again, err := m.Peek(2, 128, func(string) bool { t.Fatal("busy origin revisited within admission epoch"); return true })
	if err != nil || len(again) != 0 {
		t.Fatal(again, err)
	}
	ready, err := m.Peek(3, 128, func(string) bool { return true })
	if err != nil || len(ready) != 2 {
		t.Fatal("capacity change did not wake parked origins", len(ready), err)
	}
}
func TestResidentMailboxRejectsChangedReplayAndForgedBlockedTargetHint(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Copy(ctx, "copy", receipt, mailboxTestBucket(t, s), events[:20]); err != nil {
		t.Fatal(err)
	}
	changed := append([]StagedEvent(nil), events[:20]...)
	changed[0].Request.Depth++
	if err = m.Copy(ctx, "copy", receipt, mailboxTestBucket(t, s), changed); err == nil {
		t.Fatal("changed source replay accepted")
	}
	target := events[0].Target
	if _, err = s.policy.Trigger(target.URI, "synthetic-rule", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	hint := ResidentMailboxHint{ID: target.ID, Origin: target.Origin, Site: target.Site}
	if _, _, err = m.Page(ctx, hint, nil, 128); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked target exposed", err)
	}
	hint.Origin = "https://unrelated.test"
	if _, _, err = m.Page(ctx, hint, nil, 128); err == nil {
		t.Fatal("forged origin bypassed target verification")
	}
}

func mailboxTestBucket(t *testing.T, s *WorkerStore) uint16 {
	t.Helper()
	bucket, err := s.lab.manifest.CanonicalSiteBucket("example.test")
	if err != nil {
		t.Fatal(err)
	}
	return bucket
}
