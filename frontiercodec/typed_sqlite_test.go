package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestTypedSQLiteCandidateRowsReplayVersionsAndOrdering(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "db")
	db, err := OpenSQLite(path, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := checkedPolicy(t)
	fence := func(refs []string, commit func() error) error { return p.GuardMany(refs, commit) }
	first := CandidateRecord{ID: 9007199254740993, Candidate: frontierCandidateForTypedTest("https://one.example.test/a", 1)}
	second := first
	second.ID++
	second.Candidate.Request.URI = "https://two.example.test/b"
	second.Candidate.Sequence = 2
	second.Candidate.Origins = []int64{}
	changes := []TypedCandidateChange{{-1, first}, {-1, second}}
	if replay, err := db.ApplyTypedCandidates(ctx, "initial", changes, fence); err != nil || replay {
		t.Fatal(replay, err)
	}
	for _, want := range []CandidateRecord{first, second} {
		got, version, err := db.LoadTypedCandidate(ctx, want.ID)
		if err != nil || version != 0 || !reflect.DeepEqual(want, got) {
			t.Fatal("typed roundtrip", want, got, version, err)
		}
	}
	heads, err := db.Heads(ctx, 0, "b", 0, 8, func(string) bool { return true })
	if err != nil || len(heads) != 2 || heads[0].ID != first.ID {
		t.Fatal("BFS heads", heads, err)
	}
	first.Candidate.Request.Hops = 1
	first.Candidate.State = "completed"
	first.Candidate.Terminal = 123
	first.Candidate.LastFailure = "controlled failure"
	first.Candidate.Origins = []int64{9007199254740995, 3}
	update := []TypedCandidateChange{{0, first}}
	if _, err = db.ApplyTypedCandidates(ctx, "change", update, fence); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ApplyTypedCandidates(ctx, "stale", update, fence); !errors.Is(err, ErrReadChanged) {
		t.Fatal("stale version accepted", err)
	}
	counts, err := readTypedCounts(ctx, db.db)
	if err != nil || counts.Retained != 2 || counts.Active != 1 || counts.Pending != 1 || counts.Terminal != 1 || counts.MaxSequence != 2 {
		t.Fatal("atomic typed counts", counts, err)
	}
	var siteCount int64
	if err = db.db.QueryRowContext(ctx, "SELECT sum(active) FROM typed_site_counts").Scan(&siteCount); err != nil || siteCount != 1 {
		t.Fatal("site counts", siteCount, err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenSQLite(path, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if replay, err := db.ApplyTypedCandidates(ctx, "change", update, fence); err != nil || !replay {
		t.Fatal("durable replay", replay, err)
	}
	got, version, err := db.LoadTypedCandidate(ctx, first.ID)
	if err != nil || version != 1 || !reflect.DeepEqual(got, first) {
		t.Fatal("reopen/replay changed state", got, version, err)
	}
	update[0].After.Candidate.LastFailure = "different"
	if _, err = db.ApplyTypedCandidates(ctx, "change", update, fence); err == nil {
		t.Fatal("changed receipt accepted")
	}
	cfg := p.Configuration()
	if err = p.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	blocked := first
	blocked.ID += 100
	blocked.Candidate.Request.URI = "https://blocked.test/"
	if _, err = db.ApplyTypedCandidates(ctx, "blocked", []TypedCandidateChange{{-1, blocked}}, fence); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("policy bypass", err)
	}
	if _, _, err = db.LoadTypedCandidate(ctx, blocked.ID); err != ErrNotFound {
		t.Fatal("blocked row persisted", err)
	}
}

func frontierCandidateForTypedTest(uri string, seq int64) frontiermodel.Candidate {
	return frontiermodel.Candidate{State: "pending", Sequence: seq, Discovered: 9223372036854775000, Request: message.FetcherRequest{URI: uri, Host: "custom-host", Protocol: types.Protocol("https"), ScopeRoot: "https://root.test/", Origin: "https://source.test/", FrontierGeneration: types.UUID("generation"), RequestID: types.UUID("opaque request")}}
}
