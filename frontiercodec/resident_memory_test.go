package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestResidentInflightMutationKeepsItsSharedMemoryCharge(t *testing.T) {
	base, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	gate := &residentSyncGate{Engine: base, entered: make(chan struct{}), release: make(chan struct{})}
	pool := NewResidentMemory(1 << 20)
	p := checkedPolicy(t)
	initial := residentLifecycleChange(t, 1, "https://first.test/page", "pending")
	r, err := OpenResidentShard(context.Background(), gate, strings.Repeat("a", 64), []ResidentChange{initial}, 1<<20, p, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	before := pool.Used()
	done := make(chan error, 1)
	reserved := residentLifecycleChange(t, 1, initial.Row.URI, "reserved")
	go func() { done <- r.Apply(context.Background(), "reserve", []ResidentChange{reserved}) }()
	<-gate.entered
	current := pool.Used()
	// A different physical owner may claim every unreserved byte during fsync.
	// Completing this mutation must consume its existing credit, not race that
	// owner for memory needed to represent the already committed reservation.
	peer := pool.Capacity() - current
	if !pool.take(peer) {
		close(gate.release)
		<-done
		t.Fatal("could not reserve remaining capacity for peer")
	}
	close(gate.release)
	err = <-done
	pool.release(peer)
	if current < before {
		t.Fatalf("in-flight memory became available to another shard:before=%d during=%d", before, current)
	}
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := r.Recovery(context.Background(), "reserved", 0, 128)
	if err != nil || len(recovery) != 1 || recovery[0].ID != initial.Row.ID {
		t.Fatalf("committed reservation unavailable under peer pressure: %v %v", recovery, err)
	}
}
