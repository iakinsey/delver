package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestScopedCleanupWaitsForAffectedDecisionWithoutBlockingUnrelatedEvidence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	r := repetition.Default()
	analyzer := frontier.EvidenceAnalyzer{Repeated: r, Epoch: "epoch"}
	d, err := NewDetector(l, analyzer, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	l.publishEligibility(map[string]eligibilityStatus{"affected": {Epoch: "epoch", MinimumSites: r.MinimumSites, Active: true}, "unrelated": {Epoch: "epoch", MinimumSites: r.MinimumSites, Active: true}})
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	readDone := make(chan error, 1)
	go func() {
		readDone <- d.readWithApply(ctx, func(tx *evidenceTransaction) error {
			active, err := analyzer.RepeatedFamilyActive(tx, "affected")
			if err != nil {
				return err
			}
			if !active {
				return fmt.Errorf("missing initial decision")
			}
			return nil
		}, func() error { close(entered); <-release; return nil })
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		releaseOnce.Do(func() { close(release) })
		<-readDone
		t.Fatal(ctx.Err())
	}
	owner, err := m.RouteFamily("repeated/family/affected")
	if err != nil {
		t.Fatal(err)
	}
	cleanupEntered := make(chan struct{})
	cleanupDone := make(chan error, 1)
	go func() {
		unlock := l.lockScopedEvidence(familyGuard(owner, "repeated/family/affected"))
		err := l.withPhysicalOwner(owner, func(e Engine) error {
			close(cleanupEntered)
			return e.Commit(ctx, []Mutation{{Record: Record{Key: []byte(familyPrefix("repeated/family/affected") + "head")}, Delete: true}})
		})
		unlock()
		cleanupDone <- err
	}()
	defer func() { releaseOnce.Do(func() { close(release) }) }()
	guard := evidenceGuardKey(eligibilityGuard("affected"))
	for {
		l.operationMu.Lock()
		references := 0
		if lock := l.evidenceKeys[guard]; lock != nil {
			references = lock.references
		}
		l.operationMu.Unlock()
		if references >= 2 {
			break
		}
		if ctx.Err() != nil {
			releaseOnce.Do(func() { close(release) })
			<-readDone
			<-cleanupDone
			t.Fatal("cleanup never registered affected decision fence")
		}
		time.Sleep(time.Millisecond)
	}
	unrelated := make(chan error, 1)
	go func() {
		unrelated <- d.read(ctx, func(tx *evidenceTransaction) error {
			active, err := analyzer.RepeatedFamilyActive(tx, "unrelated")
			if err != nil {
				return err
			}
			if !active {
				return fmt.Errorf("unrelated decision changed")
			}
			return nil
		})
	}()
	var unrelatedErr error
	select {
	case unrelatedErr = <-unrelated:
	case <-ctx.Done():
		unrelatedErr = ctx.Err()
	}
	select {
	case <-cleanupEntered:
		t.Error("cleanup crossed an active affected decision")
	default:
	}
	releaseOnce.Do(func() { close(release) })
	if err = <-readDone; err != nil {
		t.Fatal(err)
	}
	if err = <-cleanupDone; err != nil {
		t.Fatal(err)
	}
	if unrelatedErr != nil {
		t.Fatal("unrelated evidence stalled behind cleanup", unrelatedErr)
	}
	if _, ok := l.cachedEligibility("affected"); ok {
		t.Fatal("cleanup left a stale cached decision")
	}
}
