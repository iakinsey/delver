package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestEligibilityProjectionSeparatesObservationAndDecisionWrites(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("c", 64), 1, 32<<20)
	m.DetectorFormat = 2
	lab, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	if err = lab.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	policy := checkedPolicy(t)
	settings := repetition.Default()
	analyzer := frontier.EvidenceAnalyzer{Repeated: settings, Epoch: "epoch"}
	detector, err := NewDetector(lab, analyzer, policy)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(support int, operation string) (checkedOperation, error) {
		prep := lab.prepareEvidence(m.Owners[0])
		prep.minimumSites = settings.MinimumSites
		tx := prep.transaction(ctx, operation, analyzer.Epoch)
		family := repetition.FamilyState{Family: repetition.Family{ID: "family", Epoch: "epoch", SupportSites: support}}
		if e := tx.Write("repeated/family/family", family); e != nil {
			prep.Close()
			return checkedOperation{}, e
		}
		if e := tx.Seal(); e != nil {
			prep.Close()
			return checkedOperation{}, e
		}
		if e := tx.buffer.Flush(ctx); e != nil {
			prep.Close()
			return checkedOperation{}, e
		}
		return prep.plan(operation, []string{"https://safe.test/"})
	}
	first, err := prepare(3, "initial")
	if err != nil {
		t.Fatal(err)
	}
	if err = lab.commitCheckedOperation(ctx, first, policy); err != nil {
		t.Fatal(err)
	}
	cached, ok := lab.cachedEligibility("family")
	if !ok || !cached.Active {
		t.Fatal("committed status not cached", cached)
	}
	holdRead := func() (chan struct{}, chan error) {
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- detector.readWithApply(ctx, func(tx *evidenceTransaction) error {
				active, e := analyzer.RepeatedFamilyActive(tx, "family")
				if e != nil {
					return e
				}
				if !active {
					return fmt.Errorf("unexpected inactive family")
				}
				return nil
			}, func() error { close(entered); <-release; return nil })
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			close(release)
			<-done
			t.Fatal("cached eligibility read did not start")
		}
		return release, done
	}
	release, readDone := holdRead()
	unchanged, err := prepare(4, "observation-only")
	if err != nil {
		close(release)
		<-readDone
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() { written <- lab.commitCheckedOperation(ctx, unchanged, policy) }()
	select {
	case err = <-written:
		if err != nil {
			close(release)
			<-readDone
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		close(release)
		<-readDone
		<-written
		t.Fatal("observation update blocked behind unchanged decision")
	}
	after, _ := lab.cachedEligibility("family")
	if after.Version != cached.Version {
		t.Fatal("unchanged eligibility invalidated readers")
	}
	close(release)
	if err = <-readDone; err != nil {
		t.Fatal(err)
	}
	release, readDone = holdRead()
	changed, err := prepare(2, "eligibility-change")
	if err != nil {
		close(release)
		<-readDone
		t.Fatal(err)
	}
	go func() { written <- lab.commitCheckedOperation(ctx, changed, policy) }()
	select {
	case err = <-written:
		close(release)
		<-readDone
		t.Fatal("eligibility change crossed active reader", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err = <-readDone; err != nil {
		t.Fatal(err)
	}
	if err = <-written; err != nil {
		t.Fatal(err)
	}
	if err = detector.read(ctx, func(tx *evidenceTransaction) error {
		active, e := analyzer.RepeatedFamilyActive(tx, "family")
		if active {
			t.Fatal("stale eligibility survived transition")
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
	// An administrative mutation invalidates the cache, retaining the original
	// database path for exemptions, purge, recovery and unsupported criteria.
	if err = lab.WithOwner(m.Owners[0], func(e Engine) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok = lab.cachedEligibility("family"); ok {
		t.Fatal("administrative cache invalidation missing")
	}
	if err = detector.read(ctx, func(tx *evidenceTransaction) error {
		active, e := analyzer.RepeatedFamilyActive(tx, "family")
		if active {
			t.Fatal("database fallback changed decision")
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEligibilityProjectionBoundsCriteriaAndReadYourWrites(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("badger", strings.Repeat("e", 64), 1, 32<<20)
	m.DetectorFormat = 2
	lab, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	if err = lab.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	lab.publishEligibility(map[string]eligibilityStatus{"family": {Epoch: "epoch", MinimumSites: 3, Active: true}})
	prep := lab.prepareEvidence(m.Owners[0])
	defer prep.Close()
	tx := prep.transaction(ctx, "pending", "epoch")
	pending := repetition.FamilyState{Family: repetition.Family{ID: "family", Epoch: "epoch", SupportSites: 2}}
	if err = tx.Write("repeated/family/family", pending); err != nil {
		t.Fatal(err)
	}
	if active, e := tx.ReadRepeatedFamilyEligibility("family", "epoch", 3); e != nil || active {
		t.Fatal("pending family read was hidden by cache", active, e)
	}
	updates := map[string]eligibilityStatus{}
	for i := 0; i < 10000; i++ {
		updates[fmt.Sprint(i)] = eligibilityStatus{Epoch: "epoch", MinimumSites: 3, Active: true}
	}
	lab.publishEligibility(updates)
	if len(lab.eligibility) > eligibilityCacheEntries || lab.eligibilityBytes > eligibilityCacheBytes {
		t.Fatal("unbounded eligibility workbench", len(lab.eligibility), lab.eligibilityBytes)
	}
	lab.eligibilityVersion = ^uint64(0)
	lab.publishEligibility(map[string]eligibilityStatus{"family": {Epoch: "new", MinimumSites: 5, Active: false}})
	if _, ok := lab.cachedEligibility("family"); ok {
		t.Fatal("eligibility version wrapped")
	}
}
