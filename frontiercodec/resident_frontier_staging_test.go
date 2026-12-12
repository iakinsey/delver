package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func residentSourceReceipt(id string) string {
	return "discovery/" + familyHash([]byte(id)) + "/00000000"
}
func TestResidentFrontierDiscoveryCoalescesBeforeAdmissionAndReplaysWithoutResurrection(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, _, _ := residentFrontierFixture(t, shards)
			ctx := context.Background()
			var input []message.FetcherRequest
			for i := 0; i < 64; i++ {
				input = append(input, message.FetcherRequest{URI: fmt.Sprintf("https://target-%d.test/path/%d", i%8, i%5), Origin: "https://feeder.test/root", ScopeRoot: "https://feeder.test/", Depth: i % 4, Hops: 1})
			}
			if err := s.StageDiscovery(ctx, "delivery", input); err != nil {
				t.Fatal(err)
			}
			source, _ := s.manifest.RouteCanonicalSite("feeder.test")
			receipt := residentSourceReceipt("delivery")
			events, err := s.lab.LoadStageChunk(ctx, source, receipt)
			if err != nil || len(events) != 64 {
				t.Fatal(events, err)
			}
			for pass := 0; pass < 100; pass++ {
				if _, err = s.DrainDiscovery(ctx, 128); err != nil {
					t.Fatal(pass, err)
				}
				if _, err = s.lab.LoadStageChunk(ctx, source, receipt); errors.Is(err, ErrNotFound) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if pass == 99 {
					t.Fatal("source receipts did not drain")
				}
			}
			s.capacity.Lock()
			active := s.active
			s.capacity.Unlock()
			// 40 unique target URLs plus the four imported fixture URLs.
			if active != 44 {
				t.Fatal("duplicate discoveries consumed capacity or unique URLs disappeared", active)
			}
			for _, mailbox := range s.mailboxes {
				nodes, err := mailbox.engine.Scan(ctx, []byte("resident/mailbox/node/"), nil, 128)
				if err != nil || len(nodes) != 0 {
					t.Fatal("consumed node survived", len(nodes), err)
				}
			}
			if err = s.StageDiscovery(ctx, "delivery", input); err != nil {
				t.Fatal("delivery replay", err)
			}
			if _, err = s.DrainDiscovery(ctx, 128); err != nil {
				t.Fatal(err)
			}
			s.capacity.Lock()
			again := s.active
			s.capacity.Unlock()
			if again != active {
				t.Fatal("replay recreated discoveries", active, again)
			}
			changed := append([]message.FetcherRequest(nil), input...)
			changed[0].URI = "https://changed.test/"
			if err = s.StageDiscovery(ctx, "delivery", changed); err == nil {
				t.Fatal("changed replay accepted")
			}
		})
	}
}
func TestResidentFrontierFullCapacityDoesNotHideRetainedURLBehindNewOriginHead(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	s.params.MaxPending = 4
	input := []message.FetcherRequest{{URI: "https://a.test/new", Origin: "https://feeder.test/root"}, {URI: hints[0].Request.URI, Origin: "https://feeder.test/root"}}
	if err := s.StageDiscovery(ctx, "full", input); err != nil {
		t.Fatal(err)
	}
	admitted, err := s.DrainDiscovery(ctx, 128)
	if err != nil || admitted != 1 {
		t.Fatal("new head pinned retained duplicate", admitted, err)
	}
	source, _ := s.manifest.RouteCanonicalSite("feeder.test")
	receipt := residentSourceReceipt("full")
	// Destination admission is durable before the separate source receipt retires.
	if _, err = s.DrainDiscovery(ctx, 128); err != nil {
		t.Fatal(err)
	}
	remaining, err := s.lab.LoadStageChunk(ctx, source, receipt)
	if err != nil || len(remaining) != 1 || remaining[0].Position != 0 {
		t.Fatal("unadmitted unique discovery was discarded", remaining, err)
	}
	mailbox := s.mailboxes[0]
	heads, err := mailbox.Peek(100, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 {
		t.Fatal(heads, err)
	}
	raw, err := mailbox.engine.Get(ctx, residentMailOriginKey("https://a.test"))
	if err != nil {
		t.Fatal(err)
	}
	var origin residentMailOrigin
	if err = json.Unmarshal(raw, &origin); err != nil {
		t.Fatal(err)
	}
	if origin.Count != 1 || origin.Head != origin.Tail || origin.Head != heads[0].ID {
		t.Fatal("nonhead consumption damaged FIFO", origin)
	}
	current, err := s.actors[0].CurrentRequest(ctx, hints[0].Request.URI)
	if err != nil || current.Record.ID != 1 || current.Record.Candidate.Request.RequestID != hints[0].Request.RequestID {
		t.Fatal("staging replaced imported URL identity", current, err)
	}
	s.capacity.Lock()
	active := s.active
	s.capacity.Unlock()
	if active != 4 {
		t.Fatal("retained duplicate consumed a new slot", active)
	}
}

type residentRouteFail struct {
	Engine
	fail bool
}

func (e *residentRouteFail) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *residentRouteFail) Commit(ctx context.Context, changes []Mutation) error {
	for _, change := range changes {
		if e.fail && string(change.Key) == string(residentRouteCursorKey) {
			return errors.New("synthetic routing progress failure")
		}
	}
	return e.Engine.Commit(ctx, changes)
}
func TestResidentFrontierRoutingReplayAfterCopyCommitKeepsEachPositionOnce(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	input := []message.FetcherRequest{{URI: "https://target.test/a", Origin: "https://feeder.test/"}, {URI: "https://target.test/a", Origin: "https://feeder.test/"}}
	if err := s.StageDiscovery(ctx, "partial", input); err != nil {
		t.Fatal(err)
	}
	failed := &residentRouteFail{Engine: s.lab.shards[0].engine, fail: true}
	s.lab.shards[0].engine = failed
	if _, err := s.routeDiscoveryPart(ctx, 0); err == nil {
		t.Fatal("routing fault not injected")
	}
	failed.fail = false
	if n, err := s.routeDiscoveryPart(ctx, 0); err != nil || n != 2 {
		t.Fatal("routing replay failed", n, err)
	}
	mailbox := s.mailboxes[0]
	hints, err := mailbox.Peek(1, 1, func(string) bool { return true })
	if err != nil || len(hints) != 1 {
		t.Fatal(hints, err)
	}
	plan, variants, err := mailbox.PrepareConsumption(ctx, hints[0], 32)
	if err != nil || len(variants) != 2 || len(plan.events) != 2 {
		t.Fatal("copy/progress interruption duplicated or lost positions", len(variants), err)
	}
	if _, err = s.DrainDiscovery(ctx, 128); err != nil {
		t.Fatal(err)
	}
}

func TestResidentFrontierBlockedPositionDoesNotPinOtherDiscoveryInItsSourceChunk(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	input := []message.FetcherRequest{{URI: "https://blocked.test/", Origin: "https://feeder.test/"}, {URI: "https://allowed.test/", Origin: "https://feeder.test/"}}
	if err := s.StageDiscovery(ctx, "late-block", input); err != nil {
		t.Fatal(err)
	}
	config := s.policy.Configuration()
	lists := append(config.Lists, protection.List{ID: "scope", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}})
	if err := s.policy.Update(config.Revision, lists, config.Rules); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 1 {
		t.Fatal("blocked source position pinned independent target", n, err)
	}
	if _, err := s.actors[0].CurrentRequest(ctx, "https://allowed.test/"); err != nil {
		t.Fatal(err)
	}
	if s.Health() != "" {
		t.Fatal("ordinary block became a resource failure", s.Health())
	}
}
func TestResidentFrontierRootURLBlockDoesNotWidenToWholeOrigin(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	input := []message.FetcherRequest{{URI: "https://url-only.test/", Origin: "https://feeder.test/"}, {URI: "https://url-only.test/allowed", Origin: "https://feeder.test/"}}
	if err := s.StageDiscovery(ctx, "url-scope", input); err != nil {
		t.Fatal(err)
	}
	// Route before the policy update so the blocked URL is the linked head.
	if _, err := s.routeDiscoveryPart(ctx, 0); err != nil {
		t.Fatal(err)
	}
	config := s.policy.Configuration()
	lists := append(config.Lists, protection.List{ID: "url", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "https://url-only.test/"}}})
	if err := s.policy.Update(config.Revision, lists, config.Rules); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 1 {
		t.Fatal("blocked root hid allowed path", n, err)
	}
	current, err := s.actors[0].CurrentRequest(ctx, input[1].URI)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Reserve(ctx, current.Record.Candidate); err != nil {
		t.Fatal("origin pacing treated root block as domain block", err)
	}
}

func TestResidentFrontierBlockedProvenanceDoesNotWaitForHistoricalCleanup(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprint(routed), func(t *testing.T) {
			s, _, _ := residentFrontierFixture(t, 1)
			ctx := context.Background()
			input := []message.FetcherRequest{{URI: "https://independent.test/page", Origin: "https://feeder.test/root", ScopeRoot: "https://feeder.test/root", Depth: 2, Hops: 1}}
			if err := s.StageDiscovery(ctx, "old-provenance", input); err != nil {
				t.Fatal(err)
			}
			if routed {
				if _, err := s.routeDiscoveryPart(ctx, 0); err != nil {
					t.Fatal(err)
				}
			}
			config := s.policy.Configuration()
			lists := append(config.Lists, protection.List{ID: "source", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "feeder.test", Domain: true}}})
			if err := s.policy.Update(config.Revision, lists, config.Rules); err != nil {
				t.Fatal(err)
			}
			if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 1 {
				t.Fatal("allowed target waited for source cleanup", n, err)
			}
			current, err := s.actors[0].CurrentRequest(ctx, input[0].URI)
			if err != nil {
				t.Fatal(err)
			}
			if current.Record.Candidate.Request.Origin != "" || current.Record.Candidate.Request.ScopeRoot != "" || !current.Record.Candidate.NormalPinned {
				t.Fatal("blocked provenance was rewritten into new active state", current)
			}
			if s.Health() != "" {
				t.Fatal(s.Health())
			}
		})
	}
}

func TestResidentFrontierMissingForeignIdentityDoesNotRetireSourceRoutingJob(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	input := []message.FetcherRequest{{URI: "https://target.test/", Origin: "https://feeder.test/"}}
	if err := s.StageDiscovery(ctx, "missing-ref", input); err != nil {
		t.Fatal(err)
	}
	receipt := residentSourceReceipt("missing-ref")
	events, err := s.lab.LoadStageChunk(ctx, s.manifest.Owners[0], receipt)
	if err != nil {
		t.Fatal(err)
	}
	key := identity("url/", events[0].Source.ID)
	old, err := s.engines[0].Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.engines[0].Commit(ctx, []Mutation{{Record: Record{Key: key}, Delete: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.routeDiscoveryPart(ctx, 0); !errors.Is(err, ErrReadChanged) {
		t.Fatal("missing foreign reference looked like a removed source chunk", err)
	}
	if _, err = s.engines[0].Get(ctx, residentRouteKey(receipt)); err != nil {
		t.Fatal("routing job was lost", err)
	}
	if err = s.engines[0].Commit(ctx, []Mutation{{Record: Record{key, old}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 1 {
		t.Fatal("repaired source reference did not resume original work", n, err)
	}
}
func TestResidentFrontierConsumesMiddleMailboxNodeWithoutChangingOtherLinks(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	s.params.MaxPending = 4
	input := []message.FetcherRequest{{URI: "https://a.test/new-head", Origin: "https://feeder.test/"}, {URI: hints[0].Request.URI, Origin: "https://feeder.test/"}, {URI: "https://a.test/new-tail", Origin: "https://feeder.test/"}}
	if err := s.StageDiscovery(ctx, "middle", input); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	raw, err := s.engines[0].Get(ctx, residentMailOriginKey("https://a.test"))
	if err != nil {
		t.Fatal(err)
	}
	var origin residentMailOrigin
	if err = json.Unmarshal(raw, &origin); err != nil {
		t.Fatal(err)
	}
	if origin.Count != 2 || origin.Head == origin.Tail {
		t.Fatal(origin)
	}
	var head, tail residentMailNode
	raw, err = s.engines[0].Get(ctx, residentMailNodeKey(origin.Head))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &head); err != nil {
		t.Fatal(err)
	}
	raw, err = s.engines[0].Get(ctx, residentMailNodeKey(origin.Tail))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &tail); err != nil {
		t.Fatal(err)
	}
	if head.Previous != 0 || head.Next != tail.ID || tail.Previous != head.ID || tail.Next != 0 {
		t.Fatal("middle removal changed unrelated FIFO nodes", head, tail)
	}
}

func TestResidentActiveReferenceUsesOwnerIdentityWithoutPayloadOrDatabaseReads(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	var originals []Engine
	for _, physical := range s.lab.shards {
		physical.mu.Lock()
		originals = append(originals, physical.engine)
		physical.engine = residentRewardReadFailure{physical.engine}
		physical.mu.Unlock()
	}
	defer func() {
		for i, physical := range s.lab.shards {
			physical.mu.Lock()
			physical.engine = originals[i]
			physical.mu.Unlock()
		}
	}()
	for i, hint := range hints {
		got, err := s.reference(context.Background(), hint.Request.URI)
		if err != nil || got.ID != int64(i+1) || got.URI != hint.Request.URI {
			t.Fatalf("active identity caused cold metadata IO: id=%d err=%v", got.ID, err)
		}
	}
}
