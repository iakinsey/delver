package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSpineFailedCleanupDropsRewritesAndUsesSynchronousFence(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	work := []Work{{URL: "http://drop.test/a", Origin: "http://drop.test", Site: "drop.test"}, {URL: "http://keep.test/a", Origin: "http://keep.test", Site: "keep.test", Source: "http://drop.test/ref"}}
	pages, err := s.Append(ctx, "input", work)
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[1].URL}, EffectiveURI: "http://drop.test/redirect"}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.SaveDelivery(ctx, seq, 1, "keep", []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = b.FailDelivery(ctx, seq, 0, "drop", work[0], 2); err != nil {
		t.Fatal(err)
	}
	if err = b.FailDelivery(ctx, seq, 1, "keep", work[1], 2); err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { u, e := url.Parse(raw); return e == nil && u.Hostname() == "drop.test" }
	cursor, slot, scanned, done, err := b.CleanupFailed(ctx, 0, -1, match, false)
	if err == nil || cursor != 0 || slot != -1 || scanned != 0 || done {
		t.Fatal("verification accepted matching metadata", cursor, slot, scanned, done, err)
	}
	cursor, slot, scanned, done, err = b.CleanupFailed(ctx, 0, -1, match, true)
	if err != nil || cursor != seq || slot != 1 || scanned != 2 || !done {
		t.Fatal(cursor, slot, scanned, done, err)
	}
	counts, err := b.Counters(ctx)
	if err != nil || counts["failed"] != 1 || counts["purged"] != 1 || counts["pending"] != 0 {
		t.Fatal(counts, err)
	}
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	raw, c, err := view.reader.snapshot.Get(spineSlotKey('f', seq, 1))
	if err != nil {
		t.Fatal(err)
	}
	data := append([]byte(nil), raw...)
	c.Close()
	view.reader.release()
	if bytes.Contains(data, []byte("drop.test")) {
		t.Fatal("failed-record reference survived cleanup")
	}
	var kept spineFailed
	if err = json.Unmarshal(data, &kept); err != nil || kept.Work.URL != work[1].URL {
		t.Fatal(err)
	}
	before := s.writesCount.Load()
	if _, _, _, _, err = b.CleanupFailed(ctx, 0, -1, match, false); err != nil {
		t.Fatal(err)
	}
	if s.writesCount.Load() != before {
		t.Fatal("verification mutated the ledger")
	}
	// Even an empty terminal pass is an authoritative purge fence, not the
	// disposable report-retirement path.
	syncBefore := s.syncCommits.Load()
	gcBefore := s.retirementCommits.Load()
	if _, _, _, done, err = b.CleanupFailed(ctx, cursor, slot, match, true); err != nil || !done {
		t.Fatal(done, err)
	}
	if s.syncCommits.Load() != syncBefore+1 || s.retirementCommits.Load() != gcBefore {
		t.Fatal("protection cleanup did not synchronize")
	}
	if err = b.RecoverFailed(ctx, seq, 1, false); err != nil {
		t.Fatal(err)
	}
}
