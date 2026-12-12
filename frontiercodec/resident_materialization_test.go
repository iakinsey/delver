package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type residentPayloadReadGate struct {
	Engine
	armed            atomic.Bool
	entered, release chan struct{}
}
type residentPayloadReadView struct {
	ReadView
	gate *residentPayloadReadGate
}

func (e *residentPayloadReadGate) ReadView(ctx context.Context) (ReadView, error) {
	view, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &residentPayloadReadView{view, e}, nil
}
func (v *residentPayloadReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	if bytes.Equal(key, residentLatestKey(1)) && v.gate.armed.CompareAndSwap(true, false) {
		close(v.gate.entered)
		select {
		case <-v.gate.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return v.ReadView.Get(ctx, key)
}

func TestResidentMaterializationDoesNotBlockOwnerAndRejectsStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	db, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gate := &residentPayloadReadGate{Engine: db, entered: make(chan struct{}), release: make(chan struct{})}
	policy := checkedPolicy(t)
	initial := []ResidentChange{residentLifecycleChange(t, 1, "https://first.test/a", "pending"), residentLifecycleChange(t, 2, "https://second.test/b", "pending")}
	if err := ImportResidentRecords(ctx, gate, "cold", []Pending{initial[0].Row, initial[1].Row}, policy); err != nil {
		t.Fatal(err)
	}
	owner, err := OpenResidentRequestOwner(ctx, gate, strings.Repeat("a", 64), initial, 1<<20, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	gate.armed.Store(true)
	result := make(chan error, 1)
	go func() { _, err := owner.Current(ctx, 1); result <- err }()
	<-gate.entered
	// Release the paused reader on every failure path before closing the owner.
	defer func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	}()
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	heads, err := owner.Select(bounded, "b", 0, 2, 1, func(string) bool { return true })
	if err != nil || len(heads) != 2 {
		t.Fatalf("payload IO blocked resident scheduling: heads=%d err=%v", len(heads), err)
	}
	next := residentLifecycleChange(t, 1, initial[0].Row.URI, "reserved")
	revision := uint64(0)
	next.ExpectedRevision = &revision
	if _, err := owner.ApplyRevision(bounded, "reserve-during-payload-read", []ResidentChange{next}); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	if err := <-result; !errors.Is(err, ErrReadChanged) {
		t.Fatalf("returned obsolete payload after owner transition: %v", err)
	}
	current, err := owner.Current(ctx, 1)
	if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" {
		t.Fatalf("new payload lost: %+v %v", current, err)
	}
}

func TestResidentDescriptorChargeDoesNotRetainPayload(t *testing.T) {
	change := residentLifecycleChange(t, 1, "https://first.test/a", "pending")
	record, err := CandidateFromPending(change.Row)
	if err != nil {
		t.Fatal(err)
	}
	current := ResidentCurrent{Record: record}
	current.Record.Candidate.Request.URI = change.Row.URI
	small := requestState(current)
	current.Record.Candidate.LastFailure = strings.Repeat("diagnostic", 10000)
	current.Record.Candidate.Origins = make([]int64, 10000)
	current.Record.Candidate.Request.ScopeRoot = "https://source.test/" + strings.Repeat("scope/", 10000)
	large := requestState(current)
	if small != large || residentRequestBytes(small) != residentRequestBytes(large) {
		t.Fatal("descriptor retains cold payload fields")
	}
	t.Logf("descriptor base+directory accounting=%d bytes, URI bytes=%d", residentRequestBytes(small)-int64(len(small.URI)), len(small.URI))
}
