package originfrontier

import (
	"context"
	"fmt"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

func TestReconciliationCannotChoosePriorityBeforeLiveSourceCommit(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	for i := 0; i < 2; i++ {
		analysis := repeatedAnalysisFixture(t, fmt.Sprintf("early-%d.test", i), int64(i+1), settings)
		if _, err := q.ObserveRepeatedAnalysis(ctx, fmt.Sprint(i), analysis, nil, settings); err != nil {
			t.Fatal(err)
		}
	}
	analysis := repeatedAnalysisFixture(t, "third.test", 3, settings)
	profile, reason := repetition.Build(analysis, nil, settings)
	if reason != "" {
		t.Fatal(reason)
	}
	id := repetition.ProfileFamilyID(profile)
	family, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "third", FamilyID: id, Settings: settings, Profile: profile})
	if err != nil || !family.Confirmed {
		t.Fatal("fixture did not confirm third independent site", family.Confirmed, err)
	}
	owner := stores[int(layout.Owners[RepeatedFamilyBucket(id)])]
	view, err := owner.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	before := ""
	for {
		o, done, err := codec.NextRepeatedOwnerObservation(ctx, spineEvidenceReader{store: owner, view: view}, id, before)
		if err != nil || done {
			view.reader.release()
			t.Fatal("missing third observation", err)
		}
		if o.Delivery == "third" {
			break
		}
		before = o.Reference
	}
	view.reader.release()
	// The maintenance worker runs between the live family's commit and its
	// source commit. It must not invent normal provenance for that delivery.
	if step, err := q.ReconcileRepeatedOwnerStep(ctx, id, before, settings); err != nil || step.WaitingSource || !step.Replay || step.Cursor == before {
		t.Fatal("same-family observation did not bypass source ownership", step, err)
	}
	source := stores[layout.Owner(profile.Site)]
	view, err = source.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: source, view: view}, "third", profile, settings)
	view.reader.release()
	if err != nil || replay.Found {
		t.Fatal("reconciliation stole the live source's initial priority", replay, err)
	}
	decision, err := q.ObserveRepeatedAnalysis(ctx, "third", analysis, nil, settings)
	if err != nil || !decision.Repeated {
		t.Fatal("confirmed live page lost repeated priority", decision, err)
	}
}

func TestRepeatedTransferStillWaitsForOriginalSourceDecision(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	a := ownerEventProfile("first.test", 0, 1)
	b := ownerEventProfile("second.test", 0, 2)
	a.Text = make([]uint64, 128)
	for i := range a.Text {
		a.Text[i] = uint64(i + 1)
	}
	b.Text = append([]uint64(nil), a.Text...)
	b.Text[len(b.Text)-1] = 1000
	if !repetition.Compare(a, b).Qualifies(settings) {
		t.Fatal("fixture profiles are not related")
	}
	if repetition.ProfileFamilyID(a) > repetition.ProfileFamilyID(b) {
		a, b = b, a
	}
	for _, p := range []repetition.Profile{a, b} {
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: p.Site, FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}); err != nil {
			t.Fatal(err)
		}
	}
	id := repetition.ProfileFamilyID(b)
	step, err := q.ReconcileRepeatedOwnerStep(ctx, id, "", settings)
	if err != nil || !step.WaitingSource || step.Cursor != "" {
		t.Fatal("cross-family transfer bypassed uncommitted source", step, err)
	}
	source := stores[layout.Owner(b.Site)]
	view, err := source.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := codec.ReadRepeatedSourceReplay(ctx, spineEvidenceReader{store: source, view: view}, b.Site, b, settings)
	view.reader.release()
	if err != nil || receipt.Found {
		t.Fatal("maintenance created initial source provenance", receipt, err)
	}
	commitRepeatedFixtureSource(t, q, codec.RepeatedOwnerEvent{Identity: b.Site, FamilyID: id, Settings: settings, Profile: b})
	step, err = q.ReconcileRepeatedOwnerStep(ctx, id, "", settings)
	if err != nil || step.WaitingSource || !step.Changed || step.FamilyID != repetition.ProfileFamilyID(a) {
		t.Fatal("committed original decision did not unblock transfer", step, err)
	}
}
