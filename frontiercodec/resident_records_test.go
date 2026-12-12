package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func residentColdFixtureRow(t *testing.T, id int64, uri string) Pending {
	t.Helper()
	row, err := CandidatePending(CandidateRecord{ID: id, Candidate: frontiermodel.Candidate{Request: message.FetcherRequest{URI: uri}, State: "pending", Sequence: id}})
	if err != nil {
		t.Fatal(err)
	}
	return row
}
func TestResidentColdRecordsPreserveExactMetadataAndRejectIdentityConflicts(t *testing.T) {
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	ctx := context.Background()
	a := residentColdFixtureRow(t, 1, "https://first.test/")
	b := residentColdFixtureRow(t, 2, "https://second.test/")
	if err = ImportResidentRecords(ctx, e, "initial", []Pending{a, b}, p); err != nil {
		t.Fatal(err)
	}
	if err = ImportResidentRecords(ctx, e, "initial", []Pending{a, b}, p); err != nil {
		t.Fatal("replay", err)
	}
	r, err := LoadResidentRecord(ctx, e, 1, p)
	if err != nil || r.ID != 1 || r.Candidate.Request.URI != a.URI || r.Candidate.Sequence != 1 {
		t.Fatal("cold round trip changed metadata", r, err)
	}
	changed := a
	changed.ID = 3
	if err = ImportResidentRecords(ctx, e, "duplicate-url", []Pending{changed}, p); err == nil {
		t.Fatal("duplicate URL assigned another stable ID")
	}
	if err = ImportResidentRecords(ctx, e, "same-page-collision", []Pending{changed, a}, p); err == nil {
		t.Fatal("within-batch conflicting identities accepted")
	}
	if err = ImportResidentRecords(ctx, e, "repeat-id", []Pending{a, a}, p); err == nil {
		t.Fatal("duplicate identity accepted")
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(a.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	fields["features"] = json.RawMessage(`{"text":"harmless synthetic body"}`)
	a.Payload, _ = json.Marshal(fields)
	if err = ImportResidentRecords(ctx, e, "body-copy", []Pending{a}, p); err == nil {
		t.Fatal("undeclared page payload accepted")
	}
}
func TestResidentColdRecordsRecheckPolicyAndDoNotRetainBlockedProvenance(t *testing.T) {
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	ctx := context.Background()
	a := residentColdFixtureRow(t, 1, "https://allowed.test/")
	var c frontiermodel.Candidate
	if err = json.Unmarshal(a.Payload, &c); err != nil {
		t.Fatal(err)
	}
	c.Request.Origin = "https://blocked.test/"
	c.Request.ScopeRoot = "https://blocked.test/"
	a.Payload, _ = json.Marshal(c)
	if _, err = p.Trigger("https://blocked.test/", "synthetic-rule", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = ImportResidentRecords(ctx, e, "sanitized-source", []Pending{a}, p); err != nil {
		t.Fatal("blocked source hid an allowed target", err)
	}
	raw, err := e.Get(ctx, residentRecordKey(1))
	if err != nil {
		t.Fatal(err)
	}
	var stored Pending
	if err = json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	c = frontiermodel.Candidate{}
	if err = json.Unmarshal(stored.Payload, &c); err != nil {
		t.Fatal(err)
	}
	if c.Request.Origin != "" || c.Request.ScopeRoot != "" {
		t.Fatal("blocked provenance persisted")
	}
	if _, err = p.Trigger("https://allowed.test/", "synthetic-rule", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, err = LoadResidentRecord(ctx, e, 1, p); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("late quarantine bypassed cold materialization", err)
	}
}
