package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeWorkerRestartAndFencedMovementPreserveNewWork(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			root := filepath.Join(t.TempDir(), "db")
			manifest, _ := NewManifest("pebble", strings.Repeat("b", 64), shards, 64<<20)
			lab, err := Create(root, manifest)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if lab != nil {
					lab.Close()
				}
			}()
			for _, owner := range manifest.Owners {
				if err = lab.RebuildNativeCounts(ctx, owner, nil); err != nil {
					t.Fatal(err)
				}
			}
			policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			retention := frontier.DefaultRetention()
			retention.CompletedFor = 0
			retention.FailedFor = 0
			retention.DedupFor = 0
			params := frontier.StoreParams{MaxPending: 16, MaxPendingPerOrigin: 16, Retention: retention}
			s, err := NewWorkerStore(ctx, lab, params, policy, nil)
			if err != nil {
				t.Fatal(err)
			}
			snapshots := map[string]CandidateRecord{}
			for i := 0; i < 4; i++ {
				uri := fmt.Sprintf("https://moving%d.test/path", i)
				if err = s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: i + 1, Hops: 1}); err != nil {
					t.Fatal(err)
				}
				_, record, _, e := s.lookup(ctx, uri)
				if e != nil {
					t.Fatal(e)
				}
				if i == 0 {
					if _, err = s.Reserve(ctx, record.Candidate); err != nil {
						t.Fatal(err)
					}
					_, record, _, err = s.lookup(ctx, uri)
					if err != nil {
						t.Fatal(err)
					}
				}
				snapshots[uri] = record
			}
			// Keep a cursor from the old owners: every shard changes its ownership epoch.
			oldScan, err := lab.StartActiveScan()
			if err != nil {
				t.Fatal(err)
			}
			for _, old := range manifest.Owners {
				next, proof, e := lab.MoveShard(ctx, old)
				if e != nil || proof.Records == 0 || next.Epoch != old.Epoch+1 {
					t.Fatal(next, proof, e)
				}
				if e = lab.Commit(ctx, old, []Mutation{{Record: Record{[]byte("stale-write"), []byte("rejected")}}}); !errors.Is(e, ErrStaleOwner) {
					t.Fatal("stale owner wrote after movement", e)
				}
			}
			if _, err = lab.SelectHeadPass(ctx, oldScan, 1, func(string) bool { return true }); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("old cursor accepted after movement", err)
			}
			if err = lab.Close(); err != nil {
				t.Fatal(err)
			}
			lab = nil
			lab, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			s, err = NewWorkerStore(ctx, lab, params, policy, nil)
			if err != nil {
				t.Fatal(err)
			}
			for uri, want := range snapshots {
				_, got, found, e := s.lookup(ctx, uri)
				if e != nil || !found {
					t.Fatal(uri, found, e)
				}
				a, _ := CandidateDigest(want)
				b, _ := CandidateDigest(got)
				if a != b {
					t.Fatal("movement or restart changed durable state", uri)
				}
			}
			if err = s.Admit(ctx, message.FetcherRequest{URI: "https://after.restart.test/new"}); err != nil {
				t.Fatal(err)
			}
			_, newRecord, _, err := s.lookup(ctx, "https://after.restart.test/new")
			if err != nil {
				t.Fatal(err)
			}
			for _, old := range snapshots {
				if old.ID == newRecord.ID || old.Candidate.Sequence == newRecord.Candidate.Sequence {
					t.Fatal("restart reused identity or sequence")
				}
			}
			counts, err := s.Counts()
			if err != nil || counts["pending_and_active"] != 5 || counts["reserved_publications"] != 1 {
				t.Fatal(counts, err)
			}
		})
	}
}
