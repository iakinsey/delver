package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func residentFixtureRow(id int64, origin string) ResidentChange {
	return ResidentChange{Row: Pending{ID: id, URI: origin + "/page", Origin: origin, Site: strings.TrimPrefix(origin, "https://"), Class: 0, Queued: true, Orders: map[string][]byte{"b": number(uint64(id)), "d": number(uint64(10000 - id)), "h": []byte(fmt.Sprintf("%s/%08d", origin, id))}}, State: "pending"}
}
func residentFixture(t *testing.T, changes []ResidentChange, e Engine) (*ResidentShard, func()) {
	t.Helper()
	if e == nil {
		var err error
		e, err = OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := OpenResidentShard(context.Background(), e, strings.Repeat("a", 64), changes, 32<<20, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	return r, func() { r.Close(); e.Close() }
}
func TestResidentOriginsPreserveOrderingAndParkBusyPrefixes(t *testing.T) {
	var rows []ResidentChange
	for i := int64(1); i <= 300; i++ {
		rows = append(rows, residentFixtureRow(i, fmt.Sprintf("https://site-%04d.test", i)))
	}
	r, close := residentFixture(t, rows, nil)
	defer close()
	ctx := context.Background()
	visited := 0
	admit := func(origin string) bool { visited++; return origin == "https://site-0300.test" }
	for i := 0; i < 2; i++ {
		got, err := r.Select(ctx, "b", 0, 1, 1, admit)
		if err != nil || len(got) != 0 {
			t.Fatal("busy prefix pass", got, err)
		}
	}
	got, err := r.Select(ctx, "b", 0, 1, 1, admit)
	if err != nil || len(got) != 1 || got[0].ID != 300 || visited != 300 {
		t.Fatal("busy prefix was revisited or hid ready origin", got, visited, err)
	}
	got, err = r.Select(ctx, "b", 0, 1, 2, func(string) bool { return true })
	if err != nil || len(got) != 1 || got[0].ID != 1 {
		t.Fatal("new admission epoch lost original priority", got, err)
	}
	got, err = r.Select(ctx, "d", 0, 1, 2, func(string) bool { return true })
	if err != nil || len(got) != 1 || got[0].ID != 300 {
		t.Fatal("depth ordering changed", got, err)
	}
}

type residentSyncGate struct {
	Engine
	entered, release chan struct{}
	reads            atomic.Int64
	once             sync.Once
}

func (e *residentSyncGate) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func (e *residentSyncGate) Get(ctx context.Context, k []byte) ([]byte, error) {
	e.reads.Add(1)
	return e.Engine.Get(ctx, k)
}
func (e *residentSyncGate) Scan(ctx context.Context, p, a []byte, n int) ([]Record, error) {
	e.reads.Add(1)
	return e.Engine.Scan(ctx, p, a, n)
}
func (e *residentSyncGate) Commit(ctx context.Context, rows []Mutation) error {
	if strings.HasPrefix(string(rows[0].Key), "resident/journal/") {
		e.once.Do(func() { close(e.entered); <-e.release })
	}
	return e.Engine.Commit(ctx, rows)
}
func TestResidentSelectionContinuesDuringSynchronousPublication(t *testing.T) {
	base, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	gate := &residentSyncGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
	a, b := residentLifecycleChange(t, 1, "https://first.test/page", "pending"), residentLifecycleChange(t, 2, "https://second.test/page", "pending")
	r, finish := residentFixture(t, []ResidentChange{a, b}, gate)
	defer finish()
	changed := residentLifecycleChange(t, 1, a.Row.URI, "reserved")
	done := make(chan error, 1)
	go func() { done <- r.Apply(context.Background(), "reserve-one", []ResidentChange{changed}) }()
	<-gate.entered
	defer func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	}()
	before := gate.reads.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	heads, err := r.Select(ctx, "b", 0, 2, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 2 {
		t.Fatal("fsync blocked unrelated origin", heads, err)
	}
	if gate.reads.Load() != before {
		t.Fatal("selection consulted retained storage")
	}
	select {
	case err := <-done:
		t.Fatal("publication acknowledged before sync", err)
	default:
	}
	close(gate.release)
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
func TestResidentReplayDoesNotRewindNewerStateAndRecovers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "db")
	e, err := OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := checkedPolicy(t)
	initial := []ResidentChange{residentLifecycleChange(t, 1, "https://first.test/page", "pending"), residentLifecycleChange(t, 2, "https://second.test/page", "pending")}
	open := func() *ResidentShard {
		r, err := OpenResidentShard(context.Background(), e, strings.Repeat("a", 64), initial, 32<<20, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	a := residentLifecycleChange(t, 1, initial[0].Row.URI, "reserved")
	if err = r.Apply(context.Background(), "reserve", []ResidentChange{a}); err != nil {
		t.Fatal(err)
	}
	a = residentLifecycleChange(t, 1, initial[0].Row.URI, "terminal")
	if err = r.Apply(context.Background(), "finish", []ResidentChange{a}); err != nil {
		t.Fatal(err)
	}
	a = residentLifecycleChange(t, 1, initial[0].Row.URI, "reserved")
	if err = r.Apply(context.Background(), "reserve", []ResidentChange{a}); err != nil {
		t.Fatal("idempotent replay", err)
	}
	r.Close()
	e.Close()
	e, err = OpenPebble(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	r = open()
	defer r.Close()
	heads, err := r.Select(context.Background(), "b", 0, 2, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 2 {
		t.Fatal("recovery rewound terminal state", heads, err)
	}
	a = residentLifecycleChange(t, 1, initial[0].Row.URI, "pending")
	if err = r.Apply(context.Background(), "reserve", []ResidentChange{a}); err == nil {
		t.Fatal("changed replay accepted")
	}
	heads, err = r.Select(context.Background(), "b", 0, 2, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 {
		t.Fatal("definite replay rejection poisoned owner", err)
	}
	r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err = r.Apply(ctx, "closed", []ResidentChange{a}); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("closed owner accepted or stranded mutation", err)
	}
}

func residentLifecycleChange(t *testing.T, id int64, uri, state string) ResidentChange {
	t.Helper()
	row := residentColdFixtureRow(t, id, uri)
	record, err := CandidateFromPending(row)
	if err != nil {
		t.Fatal(err)
	}
	record.Candidate.State = state
	if state == "terminal" {
		record.Candidate.State = "completed"
		record.Candidate.Terminal = 42
	}
	row, err = CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	return ResidentChange{Row: row, State: state}
}
