package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestResidentColdProjectionKeepsVersionFencesAndOldReplay(t *testing.T) {
	ctx := context.Background()
	manifest, _ := NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "lab"), manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p := checkedPolicy(t)
	row := residentColdFixtureRow(t, 1, "https://source.test/")
	owner, _ := manifest.RouteCanonicalSite(row.Site)
	e, err := l.ResidentOwner(owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{row}, p); err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentShard(ctx, e, manifest.SourceSHA256, []ResidentChange{{Row: row, State: "pending"}}, 32<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	record, err := CandidateFromPending(row)
	if err != nil {
		t.Fatal(err)
	}
	record.Candidate.State = "reserved"
	after, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	zero := uint64(0)
	change := ResidentChange{Row: after, State: "reserved", ExpectedRevision: &zero}
	version, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{change})
	if err != nil || version != 1 {
		t.Fatal(version, err)
	}
	view, err := e.(Snapshotter).ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if changed, err := l.CompactResidentRecord(ctx, owner, 1, p); err != nil || !changed {
		t.Fatal(changed, err)
	}
	current, err := ReadResidentCurrent(ctx, e, 1, p)
	if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" {
		t.Fatal("projection reset logical revision", current, err)
	}
	before, err := LoadResidentCurrent(ctx, view, 1, p)
	if err != nil || before.Revision != 1 {
		t.Fatal("projection invalidated pinned view", before, err)
	}
	replay, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{change})
	if err != nil || replay != 1 {
		t.Fatal("old idempotent reservation lost", replay, err)
	}
	record = current.Record
	record.Candidate.State = "dispatched"
	after, err = CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := r.ApplyRevision(ctx, "ack", []ResidentChange{{Row: after, State: "dispatched", ExpectedRevision: &version}}); err != nil || next != 2 {
		t.Fatal("expected revision stopped working after cold projection", next, err)
	}
}
