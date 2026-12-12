package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifiedDeltaRequiresExactPreviouslyVerifiedSnapshot(t *testing.T) {
	workspace := t.TempDir()
	controls := t.TempDir()
	for name, value := range map[string]string{"a": "one", "b": "two"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := protection.Open(filepath.Join(controls, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	if _, err = policy.Trigger("https://already.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	base := policy.RecoveryPolicy()
	if _, err = policy.Trigger("https://added.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	current := policy.RecoveryPolicy()
	baselinePath := filepath.Join(controls, "baseline.json")
	proofPath := filepath.Join(controls, "proof.json")
	write := func(path string, v interface{}) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(baselinePath, base)
	// Golden produced independently by the Python capture encoder for a=one,b=two.
	proof := verifiedSnapshot{Complete: true, Policy: base.Digest, Source: workspace, Files: 2, Bytes: 6, Tree: "42a44822616e0112b52c53aac7a745f1c1312806741f04b02d881420407409a5"}
	write(proofPath, proof)
	matcher, err := verifiedDeltaMatcher(context.Background(), workspace, baselinePath, proofPath, current)
	if err != nil || !matcher.Matches("https://added.test/") || matcher.Matches("https://already.test/") {
		t.Fatal("invalid composed delta", err)
	}
	if err = os.WriteFile(filepath.Join(workspace, "a"), []byte("ONE"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = verifiedDeltaMatcher(context.Background(), workspace, baselinePath, proofPath, current); err == nil {
		t.Fatal("changed snapshot accepted")
	}
	if err = os.WriteFile(filepath.Join(workspace, "a"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	proof.Policy = "wrong"
	write(proofPath, proof)
	if _, err = verifiedDeltaMatcher(context.Background(), workspace, baselinePath, proofPath, current); err == nil {
		t.Fatal("wrong baseline policy accepted")
	}
	proof.Policy = base.Digest
	write(proofPath, proof)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = verifiedDeltaMatcher(ctx, workspace, baselinePath, proofPath, current); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored", err)
	}
	if err = os.Symlink(filepath.Join(workspace, "a"), filepath.Join(workspace, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err = verifiedDeltaMatcher(context.Background(), workspace, baselinePath, proofPath, current); err == nil {
		t.Fatal("unexpected snapshot alias accepted")
	}
}
