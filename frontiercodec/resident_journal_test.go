package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
)

func TestResidentRequestMetadataAndVersionCommitAtomically(t *testing.T) {
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	ctx := context.Background()
	row := residentColdFixtureRow(t, 1, "https://first.test/")
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{row}, p); err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), []ResidentChange{{Row: row, State: "pending"}}, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	current, err := ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || current.Revision != 0 {
		t.Fatal("initial committed request", current, err)
	}
	after := current.Record
	after.Candidate.State = "reserved"
	next, err := CandidatePending(after)
	if err != nil {
		t.Fatal(err)
	}
	initialRevision := current.Revision
	change := ResidentChange{Row: next, State: "reserved", ExpectedRevision: &initialRevision}
	if err = r.Apply(ctx, "reserve-with-metadata", []ResidentChange{change}); err != nil {
		t.Fatal(err)
	}
	current, err = ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" || current.Record.Candidate.Request.URI != row.URI {
		t.Fatal("journal/pointer/request were not atomic", current, err)
	}
	if err = r.Apply(ctx, "reserve-with-metadata", []ResidentChange{change}); err != nil {
		t.Fatal("original reservation replay", err)
	}
	stale := change
	stale.State = "pending"
	candidate := current.Record.Candidate
	candidate.State = "pending"
	stale.Row, err = CandidatePending(CandidateRecord{ID: 1, Candidate: candidate})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Apply(ctx, "stale-reservation", []ResidentChange{stale}); !errors.Is(err, ErrReadChanged) {
		t.Fatal("stale metadata version accepted", err)
	}
	loaded, err := ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || loaded.Revision != 1 || loaded.Record.Candidate.State != "reserved" {
		t.Fatal("rejected operation changed durable state", loaded, err)
	}
	// Metadata is a declared typed schema, not an opaque page-analysis envelope.
	invalid := ResidentChange{Row: next, State: "pending", Candidate: &frontiermodel.Candidate{State: "reserved"}}
	if err = r.Apply(ctx, "invalid", []ResidentChange{invalid}); err == nil {
		t.Fatal("inconsistent lifecycle metadata accepted")
	}
}

type residentAmbiguousCommit struct {
	Engine
	fail bool
}

func (e *residentAmbiguousCommit) Commit(ctx context.Context, rows []Mutation) error {
	err := e.Engine.Commit(ctx, rows)
	if err == nil && e.fail && strings.HasPrefix(string(rows[0].Key), "resident/journal/") {
		return errors.New("synthetic durability acknowledgment failure")
	}
	return err
}
func TestResidentAmbiguousCommitFencesAndRecoversCommittedVersion(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	base, err := OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := checkedPolicy(t)
	ctx := context.Background()
	row := residentColdFixtureRow(t, 1, "https://first.test/")
	if err = ImportResidentRecords(ctx, base, "cold", []Pending{row}, p); err != nil {
		t.Fatal(err)
	}
	gate := &residentAmbiguousCommit{Engine: base, fail: true}
	initial := []ResidentChange{{Row: row, State: "pending"}}
	r, err := OpenResidentShard(ctx, gate, strings.Repeat("a", 64), initial, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	record, err := CandidateFromPending(row)
	if err != nil {
		t.Fatal(err)
	}
	record.Candidate.State = "reserved"
	next, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	change := ResidentChange{Row: next, State: "reserved"}
	if err = r.Apply(ctx, "ambiguous-reserve", []ResidentChange{change}); err == nil {
		t.Fatal("ambiguous commit acknowledged")
	}
	if _, err = r.Select(ctx, "b", 0, 1, 1, func(string) bool { return true }); err == nil {
		t.Fatal("uncertain owner continued selecting")
	}
	r.Close()
	if err = base.Close(); err != nil {
		t.Fatal(err)
	}
	base, err = OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	r, err = OpenResidentShard(ctx, base, strings.Repeat("a", 64), initial, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err = r.Apply(ctx, "ambiguous-reserve", []ResidentChange{change}); err != nil {
		t.Fatal("durable recovery receipt failed", err)
	}
	current, err := ReadResidentCurrent(ctx, base, 1, p)
	if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" {
		t.Fatal("lost or duplicated committed reservation", current, err)
	}
}

func TestResidentMaterializationRejectsUnconfirmedVisibleState(t *testing.T) {
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	ctx := context.Background()
	row := residentColdFixtureRow(t, 1, "https://first.test/")
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{row}, p); err != nil {
		t.Fatal(err)
	}
	// Inject a visible but unconfirmed pointer. The published read view must not
	// consume it or mistake the absence of its journal entry for storage damage.
	pointer, _ := json.Marshal(residentLatest{Sequence: 99, Position: 0})
	if err = e.db.Set(residentLatestKey(1), pointer, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	current, err := ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || current.Revision != 0 || current.Record.Candidate.State != "pending" {
		t.Fatal("unconfirmed state escaped committed materialization", current, err)
	}
}

func TestResidentNovelIdentityJoinsJournalAndRejectsRemapping(t *testing.T) {
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	ctx := context.Background()
	r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), nil, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	row := residentColdFixtureRow(t, 7, "https://first.test/")
	if err = r.Apply(ctx, "admit", []ResidentChange{{Row: row, State: "pending"}}); err != nil {
		t.Fatal(err)
	}
	current, err := ReadResidentCurrent(ctx, e, 7, p)
	if err != nil || current.Revision != 1 || current.Record.Candidate.Request.URI != row.URI {
		t.Fatal("new request not materialized", current, err)
	}
	alias := residentColdFixtureRow(t, 8, row.URI)
	if err = r.Apply(ctx, "alias", []ResidentChange{{Row: alias, State: "pending"}}); err == nil {
		t.Fatal("URL assigned a second stable ID")
	}
	remap := residentColdFixtureRow(t, 7, "https://different.test/")
	if err = r.Apply(ctx, "remap", []ResidentChange{{Row: remap, State: "pending"}}); err == nil {
		t.Fatal("existing ID repointed")
	}
	heads, err := r.Select(ctx, "b", 0, 1, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 7 {
		t.Fatal("rejected identity mutation damaged owner", heads, err)
	}
}

func TestResidentOperationRevisionSurvivesLaterMutationAndReopen(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	e, err := OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := checkedPolicy(t)
	ctx := context.Background()
	initial := []ResidentChange{{Row: residentColdFixtureRow(t, 1, "https://first.test/"), State: "pending"}}
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{initial[0].Row}, p); err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), initial, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	record, err := CandidateFromPending(initial[0].Row)
	if err != nil {
		t.Fatal(err)
	}
	record.Candidate.State = "reserved"
	row, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	reserve := ResidentChange{Row: row, State: "reserved"}
	version, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{reserve})
	if err != nil || version != 1 {
		t.Fatal(version, err)
	}
	record.Candidate.State = "dispatched"
	row, err = CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.ApplyRevision(ctx, "ack", []ResidentChange{{Row: row, State: "dispatched", ExpectedRevision: &version}})
	if err != nil || second != 2 {
		t.Fatal(second, err)
	}
	replay, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{reserve})
	if err != nil || replay != 1 {
		t.Fatal("replay returned current rather than operation revision", replay, err)
	}
	r.Close()
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err = OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	r, err = OpenResidentShard(ctx, e, strings.Repeat("a", 64), initial, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	replay, err = r.ApplyRevision(ctx, "reserve", []ResidentChange{reserve})
	if err != nil || replay != 1 {
		t.Fatal("recovered operation receipt lost revision", replay, err)
	}
	current, err := ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || current.Revision != 2 || current.Record.Candidate.State != "dispatched" {
		t.Fatal("old replay rewound current state", current, err)
	}
}
