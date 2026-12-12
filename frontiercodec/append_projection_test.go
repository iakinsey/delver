package frontiercodec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

type appendGate struct {
	Engine
	entered, release chan struct{}
	once             sync.Once
}

func (g *appendGate) Commit(ctx context.Context, rows []Mutation) error {
	g.once.Do(func() { close(g.entered); <-g.release })
	return g.Engine.Commit(ctx, rows)
}
func (g *appendGate) ReadView(ctx context.Context) (ReadView, error) {
	return g.Engine.(Snapshotter).ReadView(ctx)
}
func TestAppendJournalAcknowledgesSyncWithoutWaitingForColdProjection(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	base, err := OpenPebble(filepath.Join(root, "cold"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	gate := &appendGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
	s, err := OpenAppendProjection(ctx, gate, filepath.Join(root, "journal"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer close(gate.release)
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("p/b"), []byte("first")}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("projection did not start")
	}
	old, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("p/b"), []byte("new")}}, {Record: Record{[]byte("p/a"), []byte("a")}}}); err != nil {
		t.Fatal(err)
	}
	got, err := old.Get(ctx, []byte("p/b"))
	if err != nil || string(got) != "first" {
		t.Fatal("read view changed", string(got), err)
	}
	got, err = s.Get(ctx, []byte("p/b"))
	if err != nil || string(got) != "new" {
		t.Fatal("acknowledged journal state unavailable", string(got), err)
	}
	debt, frames, age := s.Debt()
	if debt == 0 || frames != 2 || age <= 0 {
		t.Fatal("projection debt hidden", debt, frames, age)
	}
}
func TestAppendJournalMergeDeletionSeekingAndRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "cold")
	base, err := OpenPebble(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = base.Commit(ctx, []Mutation{{Record: Record{[]byte("p/a"), []byte("a")}}, {Record: Record{[]byte("p/c"), []byte("old")}}, {Record: Record{[]byte("p/z"), []byte("z")}}}); err != nil {
		t.Fatal(err)
	}
	gate := &appendGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
	journal := filepath.Join(root, "journal")
	s, err := OpenAppendProjection(ctx, gate, journal, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte("p/b"), []byte("b")}}, {Record: Record{[]byte("p/c"), []byte("c")}}, {Record: Record{[]byte("p/a"), nil}, Delete: true}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Scan(ctx, []byte("p/"), []byte("p/a"), 128)
	want := []Record{{[]byte("p/b"), []byte("b")}, {[]byte("p/c"), []byte("c")}, {[]byte("p/z"), []byte("z")}}
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Fatal("journal/cold ordered merge", rows, err)
	}
	close(gate.release)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = base.Close(); err != nil {
		t.Fatal(err)
	}
	// An interrupted, unacknowledged tail is truncated to the last complete CRC
	// frame. Already acknowledged events and the cold checkpoint remain intact.
	file, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte{0, 1, 2})
	file.Close()
	base, err = OpenPebble(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	s, err = OpenAppendProjection(ctx, base, journal, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err = s.Scan(ctx, []byte("p/"), nil, 128)
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Fatal("restart lost committed state", rows, err)
	}
	if _, err = s.Get(ctx, []byte("p/a")); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted record returned", err)
	}
}

func TestAppendJournalBoundsDebtAndCancellationDoesNotAcknowledge(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	base, err := OpenPebble(filepath.Join(root, "cold"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	gate := &appendGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
	s, err := OpenAppendProjection(ctx, gate, filepath.Join(root, "journal"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer close(gate.release)
	payload := make([]byte, 250000)
	for i := byte(0); i < 3; i++ {
		if err = s.Commit(ctx, []Mutation{{Record: Record{[]byte{'k', i}, payload}}}); err != nil {
			t.Fatal(err)
		}
	}
	limited, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err = s.Commit(limited, []Mutation{{Record: Record{[]byte("blocked"), payload}}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("unbounded admission or wrong cancellation", err)
	}
	debt, frames, _ := s.Debt()
	if debt > 1<<20 || frames != 3 {
		t.Fatal("working budget exceeded", debt, frames)
	}
	if _, err = s.Get(ctx, []byte("blocked")); !errors.Is(err, ErrNotFound) {
		t.Fatal("cancelled append became visible", err)
	}
}

func TestAppendJournalRecoversUnprojectedAcknowledgedEventsAfterProcessExit(t *testing.T) {
	if root := os.Getenv("DELVER_APPEND_CRASH_FIXTURE"); root != "" {
		base, err := OpenPebble(filepath.Join(root, "cold"), 16<<20)
		if err != nil {
			t.Fatal(err)
		}
		gate := &appendGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
		s, err := OpenAppendProjection(context.Background(), gate, filepath.Join(root, "journal"), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{"first", "latest"} {
			if err = s.Commit(context.Background(), []Mutation{{Record: Record{[]byte("p/request"), []byte(value)}}}); err != nil {
				t.Fatal(err)
			}
		}
		// The cold writer is deliberately blocked. Exit without any destructor;
		// only events acknowledged after journal fsync may survive recovery.
		os.Exit(0)
	}
	root := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "-test.run=^TestAppendJournalRecoversUnprojectedAcknowledgedEventsAfterProcessExit$")
	command.Env = append(os.Environ(), "DELVER_APPEND_CRASH_FIXTURE="+root)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("crash fixture failed:%v %s", err, out)
	}
	base, err := OpenPebble(filepath.Join(root, "cold"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	s, err := OpenAppendProjection(context.Background(), base, filepath.Join(root, "journal"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	value, err := s.Get(context.Background(), []byte("p/request"))
	if err != nil || string(value) != "latest" {
		t.Fatal("lost acknowledged unprojected event", string(value), err)
	}
	if s.sequence != 2 {
		t.Fatal("journal replay sequence", s.sequence)
	}
}
