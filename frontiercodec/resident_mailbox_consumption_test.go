package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

func TestResidentMailboxAdmissionAndConsumptionCommitTogetherBeforeSourceAck(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i += 20 {
		if err = m.Copy(ctx, fmt.Sprint(i), receipt, mailboxTestBucket(t, s), events[i:i+20]); err != nil {
			t.Fatal(err)
		}
	}
	hints, err := m.Peek(1, 1, func(string) bool { return true })
	if err != nil || len(hints) != 1 {
		t.Fatal(hints, err)
	}
	hint := hints[0]
	plan, variants, err := m.PrepareConsumption(ctx, hint, 32)
	if err != nil {
		t.Fatal(err)
	}
	count := len(variants)
	if count == 0 {
		t.Fatal("no copied source variants")
	}
	var requestEvent StagedEvent
	for _, event := range events {
		if event.Target.ID == hint.ID {
			requestEvent = event
			break
		}
	}
	e, err := s.lab.ResidentOwner(owner)
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	request := requestEvent.Request
	request.RequestID = types.NewV4()
	request.FrontierGeneration = request.RequestID
	row, err := CandidatePending(CandidateRecord{ID: hint.ID, Candidate: frontiermodel.Candidate{Request: request, State: "pending", Sequence: 1, NormalPinned: true}})
	if err != nil {
		t.Fatal(err)
	}
	zero := uint64(0)
	change := ResidentChange{Row: row, State: "pending", ExpectedRevision: &zero}
	revision, err := r.ApplyFromMailbox(ctx, "admit-url", change, plan)
	if err != nil || revision != 1 {
		t.Fatal("atomic admission handoff failed", revision, err)
	}
	replay, err := r.ApplyFromMailbox(ctx, "admit-url", change, plan)
	if err != nil || replay != 1 {
		t.Fatal("handoff replay failed after variant deletion", replay, err)
	}
	source, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(source) != 100 {
		t.Fatal("source acknowledged before destination outbox", len(source), err)
	}
	current, err := ReadResidentCurrent(ctx, e, hint.ID, s.policy)
	if err != nil || current.Record.Candidate.Request.URI != request.URI || current.Revision != 1 {
		t.Fatal("request state not durable with source ownership", current, err)
	}
	r.Close()
	r, err = OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ready, err := r.Select(ctx, "b", 0, 1, 1, func(string) bool { return true })
	if err != nil || len(ready) != 1 || ready[0].ID != hint.ID {
		t.Fatal("admitted URL missing after recovery", ready, err)
	}
	copied, _, err := m.Page(ctx, hint, nil, 128)
	if err != nil || len(copied) != 0 {
		t.Fatal("committed variants remained runnable", len(copied), err)
	}
	flushed, err := m.FlushAcknowledgments(ctx, 128)
	if err != nil || flushed != 1 {
		t.Fatal("source acknowledgment outbox failed", flushed, err)
	}
	source, err = s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(source) != 100-count {
		t.Fatal("source positions lost/duplicated", len(source), count, err)
	}
	if flushed, err = m.FlushAcknowledgments(ctx, 128); err != nil || flushed != 0 {
		t.Fatal("source acknowledgment replay duplicated", flushed, err)
	}
	next, err := m.Peek(2, 128, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	for _, head := range next {
		if head.Origin == hint.Origin && head.ID == hint.ID {
			t.Fatal("consumed URL still blocks sibling mailbox nodes")
		}
	}
	// Retrying the original copy, even with a different transfer-operation ID,
	// must not recreate consumed positions or their ready node.
	if err = m.Copy(ctx, "replayed-copy", receipt, mailboxTestBucket(t, s), events[:20]); err != nil {
		t.Fatal(err)
	}
	page, _, err := m.Page(ctx, hint, nil, 128)
	if err != nil || len(page) != 0 {
		t.Fatal("source replay resurrected consumed variants", len(page), err)
	}
}

type mailboxCommitFault struct {
	Engine
	after   bool
	enabled bool
}

func (e *mailboxCommitFault) Commit(ctx context.Context, rows []Mutation) error {
	fault := e.enabled && len(rows) > 0 && bytes.HasPrefix(rows[0].Key, []byte("resident/journal/"))
	if fault && !e.after {
		return errors.New("synthetic before journal commit")
	}
	err := e.Engine.Commit(ctx, rows)
	if err == nil && fault {
		return errors.New("synthetic lost journal acknowledgment")
	}
	return err
}
func (e *mailboxCommitFault) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func TestResidentMailboxHandoffFailureBeforeAndAfterCommitDoesNotLoseWork(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			ctx := context.Background()
			s, owner, receipt, events := residentMailboxFixture(t)
			m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
			if err != nil {
				t.Fatal(err)
			}
			if err = m.Copy(ctx, "copy", receipt, mailboxTestBucket(t, s), events[:20]); err != nil {
				t.Fatal(err)
			}
			heads, err := m.Peek(1, 1, func(string) bool { return true })
			if err != nil || len(heads) != 1 {
				t.Fatal(heads, err)
			}
			hint := heads[0]
			plan, _, err := m.PrepareConsumption(ctx, hint, 32)
			if err != nil {
				t.Fatal(err)
			}
			var requestEvent StagedEvent
			for _, event := range events {
				if event.Target.ID == hint.ID {
					requestEvent = event
					break
				}
			}
			request := requestEvent.Request
			request.RequestID = types.NewV4()
			request.FrontierGeneration = request.RequestID
			row, err := CandidatePending(CandidateRecord{ID: hint.ID, Candidate: frontiermodel.Candidate{Request: request, State: "pending", Sequence: 1, NormalPinned: true}})
			if err != nil {
				t.Fatal(err)
			}
			zero := uint64(0)
			change := ResidentChange{Row: row, State: "pending", ExpectedRevision: &zero}
			e, err := s.lab.ResidentOwner(owner)
			if err != nil {
				t.Fatal(err)
			}
			r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, s.policy)
			if err != nil {
				t.Fatal(err)
			}
			base := s.lab.shards[owner.Shard].engine
			fault := &mailboxCommitFault{Engine: base, after: after, enabled: true}
			s.lab.shards[owner.Shard].engine = fault
			if _, err = r.ApplyFromMailbox(ctx, "handoff", change, plan); err == nil {
				t.Fatal("injected failure acknowledged")
			}
			if _, err = m.Peek(2, 1, func(string) bool { return true }); err == nil {
				t.Fatal("uncertain mailbox kept returning ready work")
			}
			r.Close()
			s.lab.shards[owner.Shard].engine = base
			restored, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
			if err != nil {
				t.Fatal(err)
			}
			r, err = OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, s.policy)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if after {
				if revision, err := restored.RetryCommittedConsumption(ctx, r, "handoff"); err != nil || revision != 1 {
					t.Fatal("committed intent not recoverable", revision, err)
				}
			} else {
				if _, err = restored.RetryCommittedConsumption(ctx, r, "handoff"); !errors.Is(err, ErrNotFound) {
					t.Fatal("failed commit left a successful receipt", err)
				}
				nextPlan, _, err := restored.PrepareConsumption(ctx, hint, 32)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = r.ApplyFromMailbox(ctx, "handoff", change, nextPlan); err != nil {
					t.Fatal("uncommitted positions could not retry", err)
				}
			}
			current, err := ReadResidentCurrent(ctx, e, hint.ID, s.policy)
			if err != nil || current.Revision != 1 {
				t.Fatal("lost or duplicate recovered URL", current, err)
			}
			if _, err = restored.FlushAcknowledgments(ctx, 128); err != nil {
				t.Fatal(err)
			}
			source, err := s.lab.LoadStageChunk(ctx, owner, receipt)
			if err != nil || len(source) >= 100 {
				t.Fatal("recovered source acknowledgments missing", len(source), err)
			}
		})
	}
}

type mailboxAckDeleteFault struct {
	Engine
	enabled bool
}

func (e *mailboxAckDeleteFault) Commit(ctx context.Context, rows []Mutation) error {
	for _, row := range rows {
		if e.enabled && row.Delete && bytes.HasPrefix(row.Key, []byte("resident/mailbox/ack/")) {
			return errors.New("synthetic outbox deletion failure")
		}
	}
	return e.Engine.Commit(ctx, rows)
}
func (e *mailboxAckDeleteFault) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func TestResidentMailboxSourceAckSurvivesFailureBeforeOutboxDeletion(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Copy(ctx, "copy", receipt, mailboxTestBucket(t, s), events[:20]); err != nil {
		t.Fatal(err)
	}
	hints, err := m.Peek(1, 1, func(string) bool { return true })
	if err != nil || len(hints) != 1 {
		t.Fatal(hints, err)
	}
	hint := hints[0]
	plan, variants, err := m.PrepareConsumption(ctx, hint, 32)
	if err != nil {
		t.Fatal(err)
	}
	var original StagedEvent
	for _, event := range events {
		if event.Target.ID == hint.ID {
			original = event
			break
		}
	}
	request := original.Request
	request.RequestID = types.NewV4()
	request.FrontierGeneration = request.RequestID
	row, err := CandidatePending(CandidateRecord{ID: hint.ID, Candidate: frontiermodel.Candidate{Request: request, State: "pending", Sequence: 1, NormalPinned: true}})
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.lab.ResidentOwner(owner)
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	zero := uint64(0)
	if _, err = r.ApplyFromMailbox(ctx, "admit", ResidentChange{Row: row, State: "pending", ExpectedRevision: &zero}, plan); err != nil {
		t.Fatal(err)
	}
	base := s.lab.shards[owner.Shard].engine
	fault := &mailboxAckDeleteFault{Engine: base, enabled: true}
	s.lab.shards[owner.Shard].engine = fault
	if _, err = m.FlushAcknowledgments(ctx, 128); err == nil {
		t.Fatal("outbox deletion failure hidden")
	}
	source, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(source) != 100-len(variants) {
		t.Fatal("source acknowledgment did not commit first", len(source), err)
	}
	fault.enabled = false
	if done, err := m.FlushAcknowledgments(ctx, 128); err != nil || done != 1 {
		t.Fatal("committed source acknowledgment could not replay", done, err)
	}
	after, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(after) != len(source) {
		t.Fatal("retry consumed additional positions", len(after), len(source), err)
	}
	s.lab.shards[owner.Shard].engine = base
}

func TestResidentMailboxUnrelatedPolicyChangeIsRetryableBeforeCommit(t *testing.T) {
	ctx := context.Background()
	s, owner, receipt, events := residentMailboxFixture(t)
	m, err := OpenResidentMailbox(ctx, s.lab, owner, s.policy, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Copy(ctx, "part", receipt, mailboxTestBucket(t, s), events[:20]); err != nil {
		t.Fatal(err)
	}
	hints, err := m.Peek(1, 1, func(string) bool { return true })
	if err != nil || len(hints) != 1 {
		t.Fatal(hints, err)
	}
	plan, _, err := m.PrepareConsumption(ctx, hints[0], 32)
	if err != nil {
		t.Fatal(err)
	}
	config := s.policy.Configuration()
	lists := append(config.Lists, protection.List{ID: "unrelated", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "unrelated.invalid", Domain: true}}})
	if err = s.policy.Update(config.Revision, lists, config.Rules); err != nil {
		t.Fatal(err)
	}
	m.writer.Lock()
	_, _, err = m.consumptionMutations(ctx, "old-plan", plan)
	m.writer.Unlock()
	if !errors.Is(err, protection.ErrChanged) {
		t.Fatal("policy revision looked like a storage failure", err)
	}
	if m.failure.Load() != nil {
		t.Fatal("policy refresh fenced mailbox storage")
	}
	fresh, _, err := m.PrepareConsumption(ctx, hints[0], 32)
	if err != nil || fresh.cursor.Policy == plan.cursor.Policy {
		t.Fatal("unrelated discovery did not remain resumable", err)
	}
}
