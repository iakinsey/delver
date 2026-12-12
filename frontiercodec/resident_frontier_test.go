package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func residentFrontierFixture(t *testing.T, shards int) (*ResidentFrontier, []frontier.Candidate, string) {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "frontier")
	m, err := NewManifest("pebble", strings.Repeat("a", 64), shards, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	policy := checkedPolicy(t)
	var initial []ResidentChange
	var hints []frontier.Candidate
	for i, uri := range []string{"https://a.test/one", "https://sub.a.test/two", "https://b.test/three", "https://c.test/four"} {
		row := residentColdFixtureRow(t, int64(i+1), uri)
		record, err := CandidateFromPending(row)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		record.Candidate.Request.Host = parsed.Host
		record.Candidate.Request.Protocol = types.Protocol(parsed.Scheme)
		record.Candidate.Request.RequestID = types.NewV4()
		record.Candidate.Request.FrontierGeneration = record.Candidate.Request.RequestID
		row, err = CandidatePending(record)
		if err != nil {
			t.Fatal(err)
		}
		owner, _ := m.RouteCanonicalSite(row.Site)
		engine, err := l.ResidentOwner(owner)
		if err != nil {
			t.Fatal(err)
		}
		if err = ImportResidentRecords(ctx, engine, uri, []Pending{row}, policy); err != nil {
			t.Fatal(err)
		}
		initial = append(initial, ResidentChange{Row: row, State: "pending"})
		hints = append(hints, record.Candidate)
	}
	p := frontier.StoreParams{Retention: frontier.Retention{CleanupInterval: frontier.Lifetime(5 * time.Minute), CleanupBatchSize: 128}, MaxPending: 100, MaxPendingPerOrigin: 10, OriginDelay: frontier.Lifetime(100 * time.Millisecond)}
	s, err := NewResidentFrontier(ctx, l, p, policy, nil, initial, 4, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	s.clock = func() time.Time { return time.Unix(1800000000, 0) }
	t.Cleanup(func() { s.Close() })
	return s, hints, root
}
func TestResidentFrontierPublicationUsesOwnerStateAndRecoversPacing(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, hints, root := residentFrontierFixture(t, shards)
			ctx := context.Background()
			reserved, err := s.ReserveBatch(ctx, hints)
			if err != nil || len(reserved) != 4 {
				t.Fatal(reserved, err)
			}
			// A duplicate delivery returns its original request without another turn.
			replay, err := s.Reserve(ctx, hints[0])
			if err != nil || replay.Request.RequestID != reserved[0].Request.RequestID {
				t.Fatal(replay, err)
			}
			if n, err := s.PublishedBatch(ctx, reserved); err != nil || n != 4 {
				t.Fatal(n, err)
			}
			owner, actor, _ := s.owner(hints[0].Request.URI)
			current, err := actor.CurrentRequest(ctx, hints[0].Request.URI)
			if err != nil || current.Record.Candidate.State != "dispatched" {
				t.Fatal(current, err)
			}
			status, err := actor.OriginStatus(ctx, "https://a.test")
			if err != nil || status.PaceUntil != s.now().Add(100*time.Millisecond).UnixNano() {
				t.Fatal(status, err)
			}
			version := status.Revision
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			l, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			// Reuse the verified baseline; typed journal recovery supplies newer state.
			var initial []ResidentChange
			for i, hint := range hints {
				row, err := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: hint})
				if err != nil {
					t.Fatal(err)
				}
				initial = append(initial, ResidentChange{Row: row, State: "pending"})
			}
			next, err := NewResidentFrontier(ctx, l, s.params, s.policy, nil, initial, 4, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			restored, err := next.actors[owner.Shard].OriginStatus(ctx, "https://a.test")
			if err != nil || restored.PaceUntil != status.PaceUntil || restored.Revision != version {
				t.Fatal(restored, err)
			}
			c, err := next.actors[owner.Shard].CurrentRequest(ctx, hints[0].Request.URI)
			if err != nil || c.Record.Candidate.Request.RequestID != hints[0].Request.RequestID || c.Record.Candidate.State != "dispatched" {
				t.Fatal(c, err)
			}
		})
	}
}
func TestResidentFrontierLateAcknowledgmentDoesNotRestoreCompletedWork(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	reserved, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	_, actor, _ := s.owner(hints[0].Request.URI)
	current, err := actor.CurrentRequest(ctx, hints[0].Request.URI)
	if err != nil {
		t.Fatal(err)
	}
	record := current.Record
	record.Candidate.State = "completed"
	record.Candidate.Terminal = s.now().UnixNano()
	row, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	if err = actor.Apply(ctx, "early-complete", []ResidentChange{{Row: row, State: "terminal", ExpectedRevision: &current.Revision}}); err != nil {
		t.Fatal(err)
	}
	if err = s.Published(reserved); err != nil {
		t.Fatal(err)
	}
	if _, err = actor.CurrentRequest(ctx, hints[0].Request.URI); !errors.Is(err, ErrNotFound) {
		t.Fatal("late queue acknowledgment resurrected completion", err)
	}
}

func TestResidentFrontierAdmissionPreservesBetterPathsAndSharedSiteCapacity(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	s.params.MaxPendingPerOrigin = 2
	request := message.FetcherRequest{URI: "https://one.independent.test/deep", Depth: 5, Hops: 2}
	if err := s.Admit(ctx, request); err != nil {
		t.Fatal(err)
	}
	owner, actor, err := s.owner(request.URI)
	if err != nil {
		t.Fatal(err)
	}
	current, err := actor.CurrentRequest(ctx, request.URI)
	if err != nil {
		t.Fatal(err)
	}
	id, sequence, requestID := current.Record.ID, current.Record.Candidate.Sequence, current.Record.Candidate.Request.RequestID
	if id <= 0 || sequence <= 4 || requestID == "" {
		t.Fatal("new admission missing durable identities", current)
	}
	request.Depth = 1
	request.Hops = 1
	if err = s.Admit(ctx, request); err != nil {
		t.Fatal(err)
	}
	current, err = actor.CurrentRequest(ctx, request.URI)
	if err != nil || current.Record.ID != id || current.Record.Candidate.Sequence != sequence || current.Record.Candidate.Request.RequestID != requestID || current.Record.Candidate.Request.Depth != 1 || current.Record.Candidate.Request.Hops != 1 {
		t.Fatal("better path replaced identity/order", current, err)
	}
	second := message.FetcherRequest{URI: "https://two.independent.test/another"}
	if err = s.Admit(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, nextActor, err := s.owner(second.URI); err != nil || nextActor != actor {
		t.Fatal("canonical-site siblings split owners", owner, err)
	}
	third := message.FetcherRequest{URI: "https://three.independent.test/third"}
	if err = s.Admit(ctx, third); !errors.Is(err, frontier.ErrCapacity) {
		t.Fatal("subdomain bypassed aggregate site budget", err)
	}
	s.capacity.Lock()
	total := s.active
	siteCount := s.sites["independent.test"]
	s.capacity.Unlock()
	if total != 6 || siteCount != 2 {
		t.Fatal("duplicate/better path consumed extra slots", total, siteCount)
	}
}

func TestResidentFrontierAcknowledgmentWaitsForFastOutcomeCommit(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	reserved, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	_, actor, _ := s.owner(hints[0].Request.URI)
	current, err := actor.CurrentRequest(ctx, hints[0].Request.URI)
	if err != nil {
		t.Fatal(err)
	}
	record := current.Record
	record.Candidate.State = "completed"
	record.Candidate.Terminal = s.now().UnixNano()
	row, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	raw := s.lab.shards[0].engine
	gate := &residentSyncGate{Engine: raw, entered: make(chan struct{}), release: make(chan struct{})}
	s.lab.shards[0].engine = gate
	completed := make(chan error, 1)
	go func() {
		completed <- actor.Apply(ctx, "fast-complete", []ResidentChange{{Row: row, State: "terminal", ExpectedRevision: &current.Revision}})
	}()
	<-gate.entered
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer release()
	reply, err := actor.answerResident(ctx, residentQuery{requestURI: hints[0].Request.URI, done: make(chan residentAnswer, 1)})
	if !errors.Is(err, ErrReadChanged) || reply.changed == nil {
		t.Fatal("in-flight outcome lacks settlement signal", err)
	}
	acknowledged := make(chan error, 1)
	go func() { acknowledged <- s.Published(reserved) }()
	select {
	case err := <-acknowledged:
		t.Fatal("publication acknowledged before outcome settled", err)
	case <-time.After(10 * time.Millisecond):
	}
	if _, err = actor.CurrentRequest(ctx, hints[2].Request.URI); err != nil {
		t.Fatal("independent origin stopped during outcome", err)
	}
	release()
	if err = <-completed; err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-acknowledged:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("publication did not wake after committed outcome")
	}
	if _, err = actor.CurrentRequest(ctx, hints[0].Request.URI); !errors.Is(err, ErrNotFound) {
		t.Fatal("late acknowledgment recreated completed work", err)
	}
}

func TestResidentFrontierWritesDoNotAcquireLegacyGlobalEvidenceWriter(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 2)
	// Native detector preparation holds this shared guard through its exact-key
	// read fence. URL-owner commits must not upgrade it to a global write lock.
	s.lab.concurrentEvidence.Store(true)
	s.lab.evidenceMaintenance.RLock()
	released := false
	defer func() {
		if !released {
			s.lab.evidenceMaintenance.RUnlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := s.Reserve(context.Background(), hints[0]); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		s.lab.evidenceMaintenance.RUnlock()
		released = true
		<-done
		t.Fatal("owner publication waited for unrelated global evidence maintenance")
	}
	s.lab.evidenceMaintenance.RUnlock()
	released = true
}
func TestResidentFrontierPendingUsesActiveDirectoryAndDeletedSeek(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, hints, _ := residentFrontierFixture(t, shards)
			ctx := context.Background()
			first, cursor, err := s.Pending(ctx, "", 2)
			if err != nil || len(first) != 2 {
				t.Fatal(first, err)
			}
			reserved, err := s.Reserve(ctx, first[1])
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Published(reserved); err != nil {
				t.Fatal(err)
			}
			rest, next, err := s.Pending(ctx, cursor, 2)
			if err != nil || len(rest) != 2 {
				t.Fatal("deleted cursor lost later work", rest, err)
			}
			if rest[0].Request.URI != hints[2].Request.URI || rest[1].Request.URI != hints[3].Request.URI {
				t.Fatal("pending export changed sequence order", rest)
			}
			end, _, err := s.Pending(ctx, next, 2)
			if err != nil || len(end) != 0 {
				t.Fatal(end, err)
			}
		})
	}
}
