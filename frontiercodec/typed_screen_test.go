package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestTypedCapturedScreenUsesReadOnlySourceAndEquivalentState(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	m, err := NewManifest("badger", strings.Repeat("b", 64), 1, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := Create(source, m)
	if err != nil {
		t.Fatal(err)
	}
	first := CandidateRecord{ID: 91, Candidate: frontierCandidateForTypedTest("https://one.test/a", 1)}
	second := CandidateRecord{ID: 92, Candidate: frontierCandidateForTypedTest("https://two.test/a", 2)}
	if _, err = capture.ApplyCandidateBatch(ctx, m.Owners[0], "source", []CandidateChange{{"missing", first}, {"missing", second}}, func(commit func() error) error { return commit() }); err != nil {
		t.Fatal(err)
	}
	if err = capture.Close(); err != nil {
		t.Fatal(err)
	}
	policy := checkedPolicy(t)
	samples := 0
	err = ScreenTypedCapturedOperations(ctx, source, filepath.Join(root, "output"), policy, policy.DestinationDigest(), 2, func(sample TypedScreenSample) error {
		samples++
		if sample.Records != 2 || sample.Transactions != 2 || sample.Seconds <= 0 {
			t.Fatal(sample)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if samples != 10 {
		t.Fatal(samples)
	}
	capture, err = openLab(source, true)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	err = capture.WithReadView(ctx, m.Owners[0], func(reader Reader) error {
		row, e := LoadPending(ctx, reader, first.ID)
		if e != nil {
			return e
		}
		record, e := CandidateFromPending(row)
		if e != nil {
			return e
		}
		if record.Candidate.LastFailure != "" {
			t.Fatal("capture was mutated")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
