package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
)

func TestNativeConstructorRecoversInterruptedEvidenceBeforeOwnedReads(t *testing.T) {
	for _, engine := range []string{"badger", "pebble"} {
		for _, blocked := range []bool{false, true} {
			name := engine + "/allowed"
			if blocked {
				name = engine + "/new-quarantine"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				m, _ := NewManifest(engine, strings.Repeat("d", 64), 2, 32<<20)
				m.DetectorFormat = 2
				root := filepath.Join(t.TempDir(), "db")
				l, err := Create(root, m)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { l.Close() }()
				for _, owner := range m.Owners {
					if err = l.RebuildNativeCounts(ctx, owner, nil); err != nil {
						t.Fatal(err)
					}
				}
				policy := checkedPolicy(t)
				params := frontier.StoreParams{Path: t.TempDir(), Retention: frontier.DefaultRetention()}
				params.Retention.CompletedFor = 0
				params.Retention.FailedFor = 0
				params.Retention.DedupFor = 0
				evidence, err := frontier.OpenStore(params)
				if err != nil {
					t.Fatal(err)
				}
				defer evidence.Close()
				evidence.SetProtection(policy)
				key := []byte("native/evidence-constructor-fixture")
				op := checkedOperation{ID: "constructor-recovery", Refs: []string{"https://safe.test/"}, Coordinator: m.Owners[0], Parts: []ShardOperation{{Owner: m.Owners[1], Mutations: []Mutation{{Record: Record{key, []byte("harmless fingerprints")}}}}}}
				l.shards[1].engine = &failCommit{Engine: l.shards[1].engine, fail: true}
				if err = l.commitCheckedOperation(ctx, op, policy); err == nil || !l.fenced.Load() {
					t.Fatal("fixture did not interrupt a durable intent", err)
				}
				if err = l.Close(); err != nil {
					t.Fatal(err)
				}
				if blocked {
					if _, err = policy.Trigger("https://safe.test/", "synthetic-rule", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
						t.Fatal(err)
					}
				}
				l, err = Open(root)
				if err != nil {
					t.Fatal(err)
				}
				store, err := NewNativeDetectorWorkerStore(ctx, l, params, policy, evidence)
				if blocked {
					if !errors.Is(err, protection.ErrBlocked) || store != nil || !l.fenced.Load() || l.workerStarted.Load() {
						t.Fatal("new quarantine was not the authoritative startup failure", err)
					}
					if _, err = l.shards[1].engine.Get(ctx, key); !errors.Is(err, ErrNotFound) {
						t.Fatal("blocked recovery restored metadata", err)
					}
					return
				}
				if err != nil || store == nil || l.fenced.Load() || !l.workerStarted.Load() {
					t.Fatal("allowed recovery could not open its worker resource", err)
				}
				value, err := l.shards[1].engine.Get(ctx, key)
				if err != nil || string(value) != "harmless fingerprints" {
					t.Fatal("recovery lost committed effects", err)
				}
			})
		}
	}
}
