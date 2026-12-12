package frontiercodec

import (
	"context"
	"testing"
	"time"
)

func TestVersionedEvidencePlanReleasesMaintenanceBeforeCommit(t *testing.T) {
	l, owner := versionFixture(t, "badger")
	ctx := context.Background()
	prep := l.prepareEvidence(owner)
	prep.enableVersionReads()
	defer prep.Close()
	key := []byte("repeated/page/maintenance-fixture")
	// Prepare a mutation while the preparation owns shared maintenance.
	if err := prep.Commit(ctx, []Mutation{{Record: Record{key, []byte("fingerprints only")}}}); err != nil {
		t.Fatal(err)
	}
	writerStarted := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		close(writerStarted)
		l.evidenceMaintenance.Lock()
		l.evidenceMaintenance.Unlock()
		close(writerDone)
	}()
	<-writerStarted
	select {
	case <-writerDone:
		t.Fatal("preparation released maintenance before planning")
	case <-time.After(20 * time.Millisecond):
	}
	op, err := prep.plan("maintenance-writer", []string{"https://safe.test/"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("planned operation retained maintenance ownership")
	}
	committed := make(chan error, 1)
	go func() { committed <- l.commitCheckedOperation(ctx, op, checkedPolicy(t)) }()
	select {
	case err := <-committed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(300 * time.Millisecond):
		prep.Close()
		<-writerDone
		<-committed
		t.Fatal("prepared commit deadlocked by recursively acquiring maintenance while its writer waits")
	}
	prep.Close()
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("maintenance lease leaked")
	}
}
