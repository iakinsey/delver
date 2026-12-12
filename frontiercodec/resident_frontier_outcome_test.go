package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentOutcomeTerminalReplayAndRecovery(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, hints, root := residentFrontierFixture(t, shards)
			ctx := context.Background()
			c, err := s.Reserve(ctx, hints[0])
			if err != nil {
				t.Fatal(err)
			}
			r := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}
			var wg sync.WaitGroup
			failures := make(chan error, 32)
			receipts := make(chan residentOutcomeReceipt, 32)
			for i := 0; i < 32; i++ {
				wg.Add(1)
				go func() { defer wg.Done(); got, e := s.applyResidentOutcome(ctx, r); failures <- e; receipts <- got }()
			}
			wg.Wait()
			close(failures)
			close(receipts)
			for e := range failures {
				if e != nil {
					t.Fatal(e)
				}
			}
			var sequence uint64
			for got := range receipts {
				if !got.Terminal || !got.RecordRepeated || got.URLID != 1 || got.Sequence == 0 {
					t.Fatal(got)
				}
				if sequence != 0 && sequence != got.Sequence {
					t.Fatal("replay changed revision", got)
				}
				sequence = got.Sequence
			}
			s.capacity.Lock()
			active, siteCount := s.active, s.sites["a.test"]
			s.capacity.Unlock()
			if active != 3 || siteCount != 1 {
				t.Fatal("capacity released more than once", active, siteCount)
			}
			if err = s.Published(c); err != nil {
				t.Fatal(err)
			}
			owner, actor, _ := s.owner(c.Request.URI)
			if _, err = actor.CurrentRequest(ctx, c.Request.URI); !errors.Is(err, ErrNotFound) {
				t.Fatal("late acknowledgment resurrected terminal request", err)
			}
			changed := r
			changed.HTTPCode = 201
			if _, err = s.applyResidentOutcome(ctx, changed); err == nil {
				t.Fatal("changed delivery replay accepted")
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			lab, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer lab.Close()
			var initial []ResidentChange
			for i, h := range hints {
				row, e := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: h})
				if e != nil {
					t.Fatal(e)
				}
				initial = append(initial, ResidentChange{Row: row, State: "pending"})
			}
			next, err := NewResidentFrontier(ctx, lab, s.params, s.policy, nil, initial, 4, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			got, err := next.applyResidentOutcome(ctx, r)
			if err != nil || got.Sequence != sequence {
				t.Fatal(got, err)
			}
			next.capacity.Lock()
			active = next.active
			next.capacity.Unlock()
			if active != 3 {
				t.Fatal("recovery lost capacity", active)
			}
			record, err := LoadResidentCurrent(ctx, next.engines[owner.Shard], 1, s.policy)
			if err != nil || record.Record.Candidate.State != "completed" {
				t.Fatal(record, err)
			}
		})
	}
}
func TestResidentOutcomeRetryOwnsCooldownAndDeadline(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	s.params.Retry = &frontier.RetryPolicy{Share: .2, Limit: 2, Base: flow.Duration(time.Second), Maximum: flow.Duration(4 * time.Second), FailureThreshold: 1, HostCooldown: flow.Duration(3 * time.Second), HostCooldownMax: flow.Duration(9 * time.Second), ProbeInterval: flow.Duration(time.Second)}
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "transport", RetryAfterMS: 2000}
	receipt, err := s.applyResidentOutcome(ctx, response)
	if err != nil || receipt.Terminal {
		t.Fatal(receipt, err)
	}
	_, actor, _ := s.owner(c.Request.URI)
	current, err := actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || current.Record.Candidate.State != "retry_wait" || current.Record.Candidate.NextAttempt != s.now().Add(2*time.Second).UnixNano() {
		t.Fatal(current, err)
	}
	origin, err := actor.OriginStatus(ctx, "https://a.test")
	if err != nil || origin.Failures != 1 || origin.CoolUntil != s.now().Add(3*time.Second).UnixNano() {
		t.Fatal(origin, err)
	}
	replay, err := s.applyResidentOutcome(ctx, response)
	if err != nil || replay != receipt {
		t.Fatal(replay, err)
	}
	origin, err = actor.OriginStatus(ctx, "https://a.test")
	if err != nil || origin.Failures != 1 {
		t.Fatal("replay doubled failure", origin, err)
	}
	s.capacity.Lock()
	active := s.active
	s.capacity.Unlock()
	if active != 4 {
		t.Fatal("retry released capacity", active)
	}
	due, err := actor.Recovery(ctx, "retry", s.now().Add(time.Second).UnixNano(), 10)
	if err != nil || len(due) != 0 {
		t.Fatal(due, err)
	}
	due, err = actor.Recovery(ctx, "retry", s.now().Add(2*time.Second).UnixNano(), 10)
	if err != nil || len(due) != 1 || due[0].ID != 1 {
		t.Fatal(due, err)
	}
	if err = s.Published(c); err != nil {
		t.Fatal(err)
	}
	current, err = actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || current.Record.Candidate.State != "retry_wait" {
		t.Fatal(current, err)
	}
}
func TestResidentOutcomeFencesGenerationAndProtection(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}
	stale := response
	stale.FrontierGeneration = types.NewV4()
	got, err := s.applyResidentOutcome(ctx, stale)
	if err != nil || got.Terminal {
		t.Fatal(got, err)
	}
	_, actor, _ := s.owner(c.Request.URI)
	current, err := actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || current.Record.Candidate.State != "reserved" {
		t.Fatal(current, err)
	}
	config := s.policy.Configuration()
	lists := []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "a.test", Domain: true}}}}
	if err = s.policy.Update(config.Revision, lists, config.Rules); err != nil {
		t.Fatal(err)
	}
	if _, err = s.applyResidentOutcome(ctx, response); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked outcome persisted", err)
	}
}

// Simulate a storage failure both before and after the synchronous commit. The
// caller cannot distinguish those cases; only reopening the owner resolves it.
type residentOutcomeFailure struct {
	Engine
	after bool
	fired bool
}

func (e *residentOutcomeFailure) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *residentOutcomeFailure) Commit(ctx context.Context, rows []Mutation) error {
	if !e.fired && len(rows) > 0 && strings.HasPrefix(string(rows[0].Key), "resident/journal/") {
		e.fired = true
		if e.after {
			if err := e.Engine.Commit(ctx, rows); err != nil {
				return err
			}
		}
		return errors.New("synthetic uncertain storage completion")
	}
	return e.Engine.Commit(ctx, rows)
}
func TestResidentOutcomeUncertainCommitRequiresRecovery(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			s, hints, root := residentFrontierFixture(t, 1)
			ctx := context.Background()
			c, err := s.Reserve(ctx, hints[0])
			if err != nil {
				t.Fatal(err)
			}
			physical := s.lab.shards[0]
			physical.mu.Lock()
			physical.engine = &residentOutcomeFailure{Engine: physical.engine, after: after}
			physical.mu.Unlock()
			response := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}
			if _, err = s.applyResidentOutcome(ctx, response); err == nil {
				t.Fatal("uncertain write acknowledged")
			}
			s.capacity.Lock()
			active := s.active
			s.capacity.Unlock()
			if active != 4 {
				t.Fatal("uncertain write released capacity", active)
			}
			if s.Health() == "" {
				t.Fatal("uncertainty not exposed")
			}
			if _, err = s.applyResidentOutcome(ctx, response); err == nil {
				t.Fatal("receipt bypassed recovery fence")
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			lab, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer lab.Close()
			var initial []ResidentChange
			for i, h := range hints {
				row, e := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: h})
				if e != nil {
					t.Fatal(e)
				}
				initial = append(initial, ResidentChange{Row: row, State: "pending"})
			}
			next, err := NewResidentFrontier(ctx, lab, s.params, s.policy, nil, initial, 4, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			got, err := next.applyResidentOutcome(ctx, response)
			if err != nil || !got.Terminal {
				t.Fatal(got, err)
			}
			next.capacity.Lock()
			active = next.active
			next.capacity.Unlock()
			if active != 3 {
				t.Fatal("recovery capacity mismatch", active)
			}
		})
	}
}

func TestResidentOutcomeFsyncWithholdsOnlyAffectedRequest(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 1)
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	physical := s.lab.shards[0]
	physical.mu.Lock()
	gate := &residentSyncGate{Engine: physical.engine, entered: make(chan struct{}), release: make(chan struct{})}
	physical.engine = gate
	physical.mu.Unlock()
	defer func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, e := s.applyResidentOutcome(ctx, message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200})
		done <- e
	}()
	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("outcome did not reach sync")
	}
	s.capacity.Lock()
	active := s.active
	s.capacity.Unlock()
	if active != 4 {
		t.Fatal("released before fsync", active)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, actor, _ := s.owner(hints[2].Request.URI)
	if _, err = actor.CurrentRequest(short, hints[2].Request.URI); err != nil {
		t.Fatal("unrelated request waited for fsync", err)
	}
	ack := make(chan error, 1)
	go func() { ack <- s.Published(c) }()
	select {
	case err := <-ack:
		t.Fatal("ack crossed uncommitted outcome", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(gate.release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = <-ack; err != nil {
		t.Fatal(err)
	}
	s.capacity.Lock()
	active = s.active
	s.capacity.Unlock()
	if active != 3 {
		t.Fatal("capacity not released after sync", active)
	}
	if _, err = actor.CurrentRequest(ctx, c.Request.URI); !errors.Is(err, ErrNotFound) {
		t.Fatal("late ack restored request", err)
	}
}

func TestResidentOutcomeImportedDeliveryNeedsNoOriginHistory(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 2)
	ctx := context.Background()
	_, actor, _ := s.owner(hints[0].Request.URI)
	current, err := actor.CurrentRequest(ctx, hints[0].Request.URI)
	if err != nil {
		t.Fatal(err)
	}
	c := current.Record.Candidate
	c.State = "dispatched"
	row, err := CandidatePending(CandidateRecord{ID: current.Record.ID, Candidate: c})
	if err != nil {
		t.Fatal(err)
	}
	if err = actor.Apply(ctx, "imported-dispatched", []ResidentChange{{Row: row, State: "dispatched", ExpectedRevision: &current.Revision}}); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.applyResidentOutcome(ctx, message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200})
	if err != nil || !receipt.Terminal {
		t.Fatal(receipt, err)
	}
}

func TestResidentOutcomeConcurrentSiblingOriginsDoNotLeakReadConflicts(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 4)
	s.params.MaxPendingPerOrigin = 100
	s.params.OriginDelay = 0
	ctx := context.Background()
	const count = 32
	for i := 0; i < count; i++ {
		if err := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://outcome-race.test/page-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	pending, _, err := s.Pending(ctx, "", 128)
	if err != nil {
		t.Fatal(err)
	}
	var hints []frontier.Candidate
	for _, c := range pending {
		if c.Request.Host == "outcome-race.test" {
			hints = append(hints, c)
		}
	}
	if len(hints) != count {
		t.Fatal("missing race fixture", len(hints))
	}
	reserved, err := s.ReserveBatch(ctx, hints)
	if err != nil || len(reserved) != count {
		t.Fatal(len(reserved), err)
	}
	start := make(chan struct{})
	failures := make(chan error, count)
	var wg sync.WaitGroup
	for _, c := range reserved {
		wg.Add(1)
		go func(c frontier.Candidate) {
			defer wg.Done()
			<-start
			receipt, err := s.applyResidentOutcome(ctx, message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200})
			if err == nil && !receipt.Terminal {
				err = errors.New("terminal response was not committed")
			}
			failures <- err
		}(c)
	}
	close(start)
	wg.Wait()
	close(failures)
	conflicts := 0
	for err := range failures {
		if err != nil {
			conflicts++
			t.Log(err)
		}
	}
	if conflicts > 0 {
		t.Fatalf("%d ordinary sibling completions leaked an optimistic conflict", conflicts)
	}
	if s.active != 4 {
		t.Fatalf("completion capacity leaked: active=%d", s.active)
	}
}

func TestResidentStorageFailureRetainsRetryWithoutHostCooldown(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	s.params.OriginDelay = 0
	s.params.Retry = &frontier.RetryPolicy{Share: .2, Limit: 2, Base: flow.Duration(time.Second), Maximum: flow.Duration(4 * time.Second), FailureThreshold: 1, HostCooldown: flow.Duration(3 * time.Second), HostCooldownMax: flow.Duration(9 * time.Second), ProbeInterval: flow.Duration(time.Second)}
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "storage"}
	receipt, err := s.applyResidentOutcome(ctx, response)
	if err != nil || receipt.Terminal {
		t.Fatal(receipt, err)
	}
	_, actor, _ := s.owner(c.Request.URI)
	origin, err := actor.OriginStatus(ctx, "https://a.test")
	if err != nil || origin.Failures != 0 || origin.CoolUntil != 0 {
		t.Fatal(origin, err)
	}
	current, err := actor.CurrentRequest(ctx, c.Request.URI)
	if err != nil || current.Record.Candidate.State != "retry_wait" || current.Record.Candidate.NextAttempt != s.now().Add(time.Second).UnixNano() {
		t.Fatal(current, err)
	}
	replay, err := s.applyResidentOutcome(ctx, response)
	if err != nil || replay != receipt {
		t.Fatal(replay, err)
	}
	if s.active != 4 {
		t.Fatal("storage retry lost capacity", s.active)
	}
}
