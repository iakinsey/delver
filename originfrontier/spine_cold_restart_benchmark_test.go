package originfrontier

// Explicit, network-free recovery validation on the closed captured fixture.
// Four existing receipts are rewritten byte-for-byte through their owners. No
// URL, visit, pending request, report, queue identity, or classification changes.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

func BenchmarkVerifyCapturedColdRestart(b *testing.B) {
	if b.N != 1 || os.Getenv("DELVER_NATIVE_COLD_PREPARE") != "isolated-restart" {
		b.Fatal("explicit isolated-restart mode and -benchtime=1x required")
	}
	layout, err := ReadLayout(os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"))
	if err != nil {
		b.Fatal(err)
	}
	for _, shard := range layout.Shards {
		resolved, err := filepath.EvalSymlinks(shard.Path)
		if err != nil || resolved != shard.Path || !isolatedCapturedShardPath(resolved) {
			b.Fatal("restart verification accepts closed isolated shards only", err)
		}
	}
	policy, err := protection.Open(os.Getenv("DELVER_NATIVE_HISTORY_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	ctx := context.Background()
	activeState := func(s *SpineStore) [10]uint64 {
		v := s.view.Load()
		return [10]uint64{v.Next, v.Pending, v.Completed, v.Failed, v.Purged, v.RoutingRecords, v.RoutingTracked, v.RoutingWork, v.RoutingEdges, v.routingTrackFrom}
	}
	for node, shard := range layout.Shards {
		func() {
			s, err := OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { s.Close() }()
			if s.cold == nil {
				b.Fatal("prepare the isolated receipt cache before restart validation", node)
			}
			before := activeState(s)
			counts, err := s.readURLCounts(ctx, "")
			if err != nil {
				b.Fatal(err)
			}
			recovery := policy.RecoveryPolicy()
			selector, err := newNativeAccountingSelector(recovery.Entries, recovery.Targets)
			if err != nil {
				b.Fatal(err)
			}
			view, err := s.acquireView()
			if err != nil {
				b.Fatal(err)
			}
			it, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
			if err != nil {
				view.reader.release()
				b.Fatal(err)
			}
			var key, raw []byte
			var receipt nativeURLReceipt
			for inspected, valid := 0, it.First(); valid && inspected < 128; inspected, valid = inspected+1, it.Next() {
				if len(it.Key()) != 33 || len(it.Value()) > maximumPageEventBytes {
					it.Close()
					view.reader.release()
					b.Fatal("invalid bounded restart fixture receipt")
				}
				if err = json.Unmarshal(it.Value(), &receipt); err != nil {
					break
				}
				if selector.matches(receipt.Host, it.Key()) {
					continue
				}
				key, raw = bytes.Clone(it.Key()), bytes.Clone(it.Value())
				break
			}
			err = errors.Join(err, it.Error(), it.Close())
			view.reader.release()
			if err != nil || len(key) == 0 {
				b.Fatal("no permitted receipt in the bounded restart window", err)
			}
			err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
				return policy.GuardDestinationDigest(recovery.Digest, commit)
			}, apply: func(v *spineView, batch *pebble.Batch) error {
				return preparedURLSet(v, batch, key, raw)
			}}).err
			if err != nil {
				b.Fatal(err)
			}
			if err = s.Close(); err != nil {
				b.Fatal(err)
			}
			started := time.Now()
			s, err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
			if err != nil {
				b.Fatal(err)
			}
			if s.cold == nil || !s.cold.isDirty(key) || s.cold.markedBits.Load() == 0 {
				b.Fatal("clean restart lost its bounded invalidation state", node)
			}
			if _, _, usable := s.cold.receipt(key, receipt.Host, receipt.URI); usable {
				b.Fatal("dirty receipt bypassed the primary database")
			}
			stored, closer, err := s.db.Get(key)
			if err != nil {
				b.Fatal(err)
			}
			same := bytes.Equal(stored, raw)
			closer.Close()
			afterCounts, err := s.readURLCounts(ctx, "")
			if err != nil || !same || activeState(s) != before || afterCounts != counts {
				b.Fatal("cache restart changed logical state", node, err)
			}
			b.Logf("shard=%d retained=%d dirty_bytes=%d restart=%s logical_state_unchanged=true primary_fallback_verified=true", node, counts.Known, len(s.cold.dirty)*8, time.Since(started))
		}()
	}
}
