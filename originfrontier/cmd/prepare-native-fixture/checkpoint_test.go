package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeCheckpointIsConsistentAndWorkingWritesLeaveSourceUntouched(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			source, target := filepath.Join(root, "source"), filepath.Join(root, "working")
			policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
			if e != nil {
				t.Fatal(e)
			}
			defer policy.Close()
			options := next.ReadyQueueOptions{Key: source, Strategy: next.BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, CacheBudgetMB: 16, Policy: policy}
			q, e := next.OpenSpineQueue(ctx, source, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			if n, e := q.Discover(ctx, []message.FetcherRequest{{URI: "https://source.test/"}}, true); e != nil || n != 1 {
				t.Fatal(n, e)
			}
			manifest := filepath.Join(source, "ownership.json")
			raw, e := os.ReadFile(manifest)
			if e != nil {
				t.Fatal(e)
			}
			want := fmt.Sprintf("%x", sha256.Sum256(raw))
			if e = checkpointNativeFixtureOwned(ctx, manifest, want, target); e == nil {
				t.Fatal("checkpoint bypassed a live writer")
			}
			if _, e = os.Stat(target); !os.IsNotExist(e) {
				t.Fatal("rejected checkpoint created a working directory", e)
			}
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			if e = checkpointNativeFixtureOwned(ctx, manifest, want, target); e != nil {
				t.Fatal(e)
			}
			proofRaw, e := os.ReadFile(filepath.Join(target, "fixture-checkpoint.json"))
			var proof struct {
				Complete bool `json:"complete"`
				Shards   int  `json:"shards"`
			}
			if e != nil || json.Unmarshal(proofRaw, &proof) != nil || !proof.Complete || proof.Shards != shards {
				t.Fatal("checkpoint proof omitted its closed shard owners", proof, e)
			}
			options.Key = target
			working, e := next.OpenSpineQueue(ctx, target, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			if n, e := working.Discover(ctx, []message.FetcherRequest{{URI: "https://working.test/"}}, true); e != nil || n != 1 {
				t.Fatal(n, e)
			}
			if e = working.Close(); e != nil {
				t.Fatal(e)
			}
			after, e := os.ReadFile(manifest)
			if e != nil || string(after) != string(raw) {
				t.Fatal("source ownership changed", e)
			}
			options.Key = source
			q, e = next.OpenSpineQueue(ctx, source, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer q.Close()
			counts, e := q.Counts()
			if e != nil || counts["pending_and_active"] != 1 {
				t.Fatal("working copy modified source records", counts, e)
			}
		})
	}
}
