package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/types"
)

func TestResidentReservedAndRetryStreamsSurvivePromotionAndRestart(t *testing.T) {
	ctx := context.Background()
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	initial := []ResidentChange{residentLifecycleChange(t, 1, "https://first.test/", "pending"), residentLifecycleChange(t, 2, "https://second.test/", "reserved")}
	for i, due := range []int64{100, 200} {
		row := residentColdFixtureRow(t, int64(i+3), "https://retry.test/"+string(rune('a'+i)))
		record, err := CandidateFromPending(row)
		if err != nil {
			t.Fatal(err)
		}
		record.Candidate.State = "retry_wait"
		record.Candidate.NextAttempt = due
		row, err = CandidatePending(record)
		if err != nil {
			t.Fatal(err)
		}
		initial = append(initial, ResidentChange{Row: row, State: "retry_wait"})
	}
	rows := []Pending{}
	for _, change := range initial {
		rows = append(rows, change.Row)
	}
	if err = ImportResidentRecords(ctx, e, "cold", rows, p); err != nil {
		t.Fatal(err)
	}
	open := func() *ResidentShard {
		r, err := OpenResidentShard(ctx, e, strings.Repeat("a", 64), initial, 32<<20, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	reserved, err := r.Recovery(ctx, "reserved", 0, 128)
	if err != nil || len(reserved) != 1 || reserved[0].ID != 2 {
		t.Fatal(reserved, err)
	}
	due, err := r.Recovery(ctx, "retry", 150, 128)
	if err != nil || len(due) != 1 || due[0].ID != 3 {
		t.Fatal("deadline ordering", due, err)
	}
	fresh, err := r.Select(ctx, "b", 0, 128, 1, func(string) bool { return true })
	if err != nil || len(fresh) != 1 || fresh[0].ID != 1 {
		t.Fatal("recovery leaked into fresh work", fresh, err)
	}
	current, err := ReadResidentCurrent(ctx, e, 3, p)
	if err != nil {
		t.Fatal(err)
	}
	record := current.Record
	record.Candidate.State = "pending"
	record.Candidate.NextAttempt = 0
	record.Candidate.Request.Attempt++
	record.Candidate.Request.RequestID = types.NewV4()
	record.Candidate.Request.FrontierGeneration = types.NewV4()
	row, err := CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	version := current.Revision
	if _, err = r.ApplyRevision(ctx, "promote-retry", []ResidentChange{{Row: row, State: "pending", ExpectedRevision: &version}}); err != nil {
		t.Fatal(err)
	}
	current, err = ReadResidentCurrent(ctx, e, 2, p)
	if err != nil {
		t.Fatal(err)
	}
	record = current.Record
	record.Candidate.State = "dispatched"
	row, err = CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Apply(ctx, "ack-reserved", []ResidentChange{{Row: row, State: "dispatched"}}); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r = open()
	defer r.Close()
	reserved, err = r.Recovery(ctx, "reserved", 0, 128)
	if err != nil || len(reserved) != 0 {
		t.Fatal("acknowledged reservation revived", reserved, err)
	}
	due, err = r.Recovery(ctx, "retry", 300, 128)
	if err != nil || len(due) != 1 || due[0].ID != 4 {
		t.Fatal("promoted retry revived", due, err)
	}
	retries, err := r.Select(ctx, "t", 2, 128, 1, func(string) bool { return true })
	if err != nil || len(retries) != 1 || retries[0].ID != 3 {
		t.Fatal("ready retry lost its retry stream", retries, err)
	}
}
