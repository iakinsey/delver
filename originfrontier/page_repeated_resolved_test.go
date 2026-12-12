package originfrontier

import (
	"context"
	"errors"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

func TestResolvedLiveFamilyDoesNotRecreateCompletedReconciliation(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	first := repeatedAnalysisFixture(t, "first.test", 1, settings)
	decision, err := q.ObserveRepeatedAnalysis(ctx, "first", first, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		step, _, err := q.ReconcileRepeatedOwnerPending(ctx, decision.FamilyID, settings)
		if err != nil {
			t.Fatal(err)
		}
		if step.Done {
			break
		}
	}
	readJob := func() error {
		store := stores[int(layout.Owners[RepeatedFamilyBucket(decision.FamilyID)])]
		view, err := store.acquireSpineView(true)
		if err != nil {
			return err
		}
		defer view.reader.release()
		_, err = codec.ReadRepeatedOwnerReconcileJob(ctx, spineEvidenceReader{store: store, view: view}, decision.FamilyID)
		return err
	}
	if err := readJob(); !errors.Is(err, codec.ErrNotFound) {
		t.Fatal("initial proposal did not finish reconciliation", err)
	}
	for i, host := range []string{"second.test", "third.test"} {
		analysis := repeatedAnalysisFixture(t, host, int64(i+2), settings)
		got, err := q.ObserveRepeatedAnalysis(ctx, host, analysis, nil, settings)
		if err != nil || got.FamilyID != decision.FamilyID {
			t.Fatal("live match changed family", got, err)
		}
		if err := readJob(); !errors.Is(err, codec.ErrNotFound) {
			t.Fatal("resolved live observation recreated background lookup", err)
		}
		if i == 1 && !got.Repeated {
			t.Fatal("third independent site did not confirm live classification")
		}
	}
}

func TestResolvedLiveFamilyPreservesActiveProposalCursor(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	first := repeatedAnalysisFixture(t, "first.test", 1, settings)
	decision, err := q.ObserveRepeatedAnalysis(ctx, "first", first, nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	store := stores[int(layout.Owners[RepeatedFamilyBucket(decision.FamilyID)])]
	read := func() codec.RepeatedOwnerReconcileJob {
		view, err := store.acquireSpineView(true)
		if err != nil {
			t.Fatal(err)
		}
		defer view.reader.release()
		job, err := codec.ReadRepeatedOwnerReconcileJob(ctx, spineEvidenceReader{store: store, view: view}, decision.FamilyID)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	before := read()
	second := repeatedAnalysisFixture(t, "second.test", 2, settings)
	if _, err := q.ObserveRepeatedAnalysis(ctx, "second", second, nil, settings); err != nil {
		t.Fatal(err)
	}
	if after := read(); after != before {
		t.Fatal("resolved observation restarted proposal reconciliation", before, after)
	}
	profile, reason := repetition.Build(first, nil, settings)
	if reason != "" {
		t.Fatal(reason)
	}
	// The hint is not part of the semantic receipt. Replay through an older
	// conservative caller must preserve the completed live observation.
	_, replay, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "first", FamilyID: decision.FamilyID, Profile: profile, Settings: settings, Resolved: true})
	if err != nil || !replay {
		t.Fatal("scheduling hint changed replay identity", replay, err)
	}
	if after := read(); after != before {
		t.Fatal("hint replay changed durable job", before, after)
	}
}
