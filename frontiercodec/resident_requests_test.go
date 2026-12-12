package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type residentCountReads struct {
	Engine
	reads    atomic.Int64
	metadata atomic.Int64
}

func (e *residentCountReads) Get(ctx context.Context, key []byte) ([]byte, error) {
	e.reads.Add(1)
	for _, prefix := range []string{"resident/record/", "resident/latest/", "resident/exact/", "resident/cold-version/"} {
		if strings.HasPrefix(string(key), prefix) {
			e.metadata.Add(1)
			break
		}
	}
	return e.Engine.Get(ctx, key)
}
func (e *residentCountReads) ReadView(ctx context.Context) (ReadView, error) {
	v, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &residentCountReadView{ReadView: v, owner: e}, nil
}

type residentCountReadView struct {
	ReadView
	owner *residentCountReads
}

func (v *residentCountReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	v.owner.reads.Add(1)
	for _, prefix := range []string{"resident/record/", "resident/latest/", "resident/exact/", "resident/cold-version/"} {
		if strings.HasPrefix(string(key), prefix) {
			v.owner.metadata.Add(1)
			break
		}
	}
	return v.ReadView.Get(ctx, key)
}
func (v *residentCountReadView) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	v.owner.reads.Add(1)
	return v.ReadView.Scan(ctx, prefix, after, limit)
}
func (e *residentCountReads) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	e.reads.Add(1)
	return e.Engine.Scan(ctx, prefix, after, limit)
}

func TestResidentRequestOwnerMaterializesSelectedIdentityAndKeepsMutationsResident(t *testing.T) {
	ctx := context.Background()
	base, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	e := &residentCountReads{Engine: base}
	p := checkedPolicy(t)
	first := residentLifecycleChange(t, 1, "https://first.test/a", "pending")
	initial := []ResidentChange{first, residentLifecycleChange(t, 2, "https://second.test/b", "dispatched")}
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{initial[0].Row, initial[1].Row}, p); err != nil {
		t.Fatal(err)
	}
	open := func() *ResidentShard {
		r, err := OpenResidentRequestOwner(ctx, e, strings.Repeat("a", 64), initial, 1<<20, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	defer func() { r.Close() }()
	before := e.reads.Load()
	current, err := r.CurrentRequest(ctx, "https://FIRST.test/a#fragment")
	if err != nil || current.Record.ID != 1 || current.Revision != 0 {
		t.Fatal(current, err)
	}
	// Callers cannot mutate the owner's provenance through a returned slice.
	current.Record.Candidate.Origins = append(current.Record.Candidate.Origins, 99)
	again, err := r.Current(ctx, 1)
	if err != nil || len(again.Record.Candidate.Origins) != 0 {
		t.Fatal(again, err)
	}
	dispatched, err := r.Current(ctx, 2)
	if err != nil || dispatched.Record.Candidate.State != "dispatched" {
		t.Fatal(dispatched, err)
	}
	if e.reads.Load() <= before {
		t.Fatal("full payload was not explicitly materialized from selected identity")
	}
	before = e.reads.Load()
	if _, err = r.CurrentRequest(ctx, "https://unknown.test/"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if e.reads.Load() != before {
		t.Fatal("unknown active URL triggered a historical lookup")
	}
	reserved := residentLifecycleChange(t, 1, first.Row.URI, "reserved")
	reserved.ExpectedRevision = &again.Revision
	metadataReads := e.metadata.Load()
	revision, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{reserved})
	if err != nil {
		t.Fatal(err)
	}
	if e.metadata.Load() != metadataReads {
		t.Fatal("owned reservation reconstructed URL state from database")
	}
	before = e.reads.Load()
	current, err = r.Current(ctx, 1)
	if err != nil || current.Revision != revision || current.Record.Candidate.State != "reserved" {
		t.Fatal(current, err)
	}
	if e.reads.Load() <= before {
		t.Fatal("committed payload was not materialized")
	}
	stale := residentLifecycleChange(t, 1, first.Row.URI, "pending")
	oldVersion := uint64(0)
	stale.ExpectedRevision = &oldVersion
	metadataReads = e.metadata.Load()
	if err = r.Apply(ctx, "stale-owned-transition", []ResidentChange{stale}); !errors.Is(err, ErrReadChanged) {
		t.Fatal("owner accepted a stale lifecycle transition", err)
	}
	if e.metadata.Load() != metadataReads {
		t.Fatal("stale transition queried cold versions")
	}
	current, err = r.Current(ctx, 1)
	if err != nil || current.Revision != revision || current.Record.Candidate.State != "reserved" {
		t.Fatal("rejected transition did not restore owned request", current, err)
	}
	terminal := residentLifecycleChange(t, 1, first.Row.URI, "terminal")
	terminal.ExpectedRevision = &revision
	if err = r.Apply(ctx, "complete-before-ack", []ResidentChange{terminal}); err != nil {
		t.Fatal(err)
	}
	before = e.reads.Load()
	if _, err = r.Current(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("completed work retained as active", err)
	}
	if e.reads.Load() != before {
		t.Fatal("completed lookup implicitly loaded history")
	}
	if replay, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{reserved}); err != nil || replay != revision {
		t.Fatal("old operation receipt lost after completion", replay, err)
	}
	if _, err = r.Current(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("replaying an old reservation resurrected completed work", err)
	}
	r.Close()
	r = open()
	if _, err = r.CurrentRequest(ctx, first.Row.URI); !errors.Is(err, ErrNotFound) {
		t.Fatal("restart resurrected completed baseline request", err)
	}
	current, err = r.Current(ctx, 2)
	if err != nil || current.Record.Candidate.State != "dispatched" {
		t.Fatal("restart lost queue ownership", current, err)
	}
}

func TestResidentRequestOwnerHoldsAffectedRequestsDuringSync(t *testing.T) {
	ctx := context.Background()
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	gate := &residentSyncGate{Engine: e, entered: make(chan struct{}), release: make(chan struct{})}
	initial := []ResidentChange{residentLifecycleChange(t, 1, "https://first.test/", "pending"), residentLifecycleChange(t, 2, "https://second.test/", "pending")}
	p := checkedPolicy(t)
	if err = ImportResidentRecords(ctx, e, "cold", []Pending{initial[0].Row, initial[1].Row}, p); err != nil {
		t.Fatal(err)
	}
	r, err := OpenResidentRequestOwner(ctx, gate, strings.Repeat("a", 64), initial, 1<<20, p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	next := residentLifecycleChange(t, 1, initial[0].Row.URI, "reserved")
	done := make(chan error, 1)
	go func() { done <- r.Apply(ctx, "reserve", []ResidentChange{next}) }()
	<-gate.entered
	// Always release the writer, including when an assertion fails.
	var once atomic.Bool
	release := func() {
		if once.CompareAndSwap(false, true) {
			close(gate.release)
		}
	}
	defer release()
	if _, err = r.Current(ctx, 1); !errors.Is(err, ErrReadChanged) {
		t.Fatal("uncommitted request exposed", err)
	}
	if _, err = r.CurrentRequest(ctx, initial[0].Row.URI); !errors.Is(err, ErrReadChanged) {
		t.Fatal("URL lookup exposed uncommitted state", err)
	}
	sibling, err := r.Current(ctx, 2)
	if err != nil || sibling.Record.Candidate.State != "pending" {
		t.Fatal("unrelated origin blocked on sync", sibling, err)
	}
	release()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	current, err := r.Current(ctx, 1)
	if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" {
		t.Fatal(current, err)
	}
}
