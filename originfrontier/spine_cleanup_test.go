package originfrontier

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSpinePageCleanupPreservesReadySiblingAndDurability(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	b := &SpinePageBackend{Store: s}
	w := []Work{{URL: "http://drop.test/a", Origin: "http://drop.test", Site: "drop.test"}, {URL: "http://keep.test/a", Origin: "http://keep.test", Site: "keep.test", Source: "http://drop.test/ref"}}
	pages, err := s.Append(ctx, "input", w)
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(pages[0].Sequence)
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w[1].URL}, EffectiveURI: "http://drop.test/redirect"}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.SaveDelivery(ctx, seq, 1, "delivery", []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { u, e := url.Parse(raw); return e == nil && u.Hostname() == "drop.test" }
	if _, _, _, _, _, err = b.Cleanup(ctx, 0, match, false); err == nil {
		t.Fatal("verification missed blocked metadata")
	}
	s.commitBatch = func(*pebble.Batch) error { return errors.New("injected sync failure") }
	if cursor, n, _, _, done, e := b.Cleanup(ctx, 0, match, true); e == nil || cursor != 0 || n != 0 || done {
		t.Fatal(cursor, n, done, e)
	}
	frame, e := b.Frame(ctx, seq)
	if e != nil || frame.Work[0].URL != w[0].URL {
		t.Fatal("failed commit changed state", e)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	cursor, n, deleted, rewritten, done, err := b.Cleanup(ctx, 0, match, true)
	if err != nil || n != 2 || deleted != 1 || rewritten != 1 || !done {
		t.Fatal(cursor, n, deleted, rewritten, done, err)
	}
	frame, err = b.Frame(ctx, seq)
	if err != nil || frame.Work[0].URL != "" || frame.Work[1].URL != w[1].URL || frame.Work[1].Source != "" || !pageSlotDone(frame.Completed, 0) {
		t.Fatal(frame, err)
	}
	heads, err := b.ReadyOriginHeads(ctx, PageOriginHead{}, 128)
	if err != nil || len(heads) != 1 || heads[0].Origin != "http://keep.test" {
		t.Fatal(heads, err)
	}
	view, e := s.acquireView()
	if e != nil {
		t.Fatal(e)
	}
	for _, k := range [][]byte{spineKey('h', uint64(seq)), spineKey('p', uint64(seq)), spineDeliveryKey(uint64(seq), 1)} {
		raw, c, e := view.reader.snapshot.Get(k)
		if e != nil {
			t.Fatal(e)
		}
		bad := bytes.Contains(raw, []byte("drop.test"))
		c.Close()
		if bad {
			t.Fatal("blocked metadata remains")
		}
	}
	view.reader.release()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	counts, e := b.Counters(ctx)
	if e != nil || counts["pending"] != 1 || counts["purged"] != 1 {
		t.Fatal(counts, e)
	}
	before := s.writesCount.Load()
	if _, _, _, _, _, e = b.Cleanup(ctx, 0, match, false); e != nil {
		t.Fatal(e)
	}
	if s.writesCount.Load() != before {
		t.Fatal("verification wrote state")
	}
	syncs, gcs := s.syncCommits.Load(), s.retirementCommits.Load()
	if _, _, _, _, done, e = b.Cleanup(ctx, cursor, match, true); e != nil || !done {
		t.Fatal(done, e)
	}
	if s.syncCommits.Load() != syncs+1 || s.retirementCommits.Load() != gcs {
		t.Fatal("missing final synchronous protection fence")
	}
}

func TestSpinePageCleanupBoundAndDeletedSeekCursor(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	w := make([]Work, 128)
	for i := range w {
		w[i] = Work{URL: "http://drop.test/a", Origin: "http://drop.test", Site: "drop.test"}
	}
	for _, id := range []string{"one", "two"} {
		if _, e = s.Append(ctx, id, w); e != nil {
			t.Fatal(e)
		}
	}
	cursor, n, d, _, done, e := b.Cleanup(ctx, 0, func(string) bool { return true }, true)
	if e != nil || n != 128 || d != 128 || done {
		t.Fatal(cursor, n, d, done, e)
	}
	cursor, n, d, _, done, e = b.Cleanup(ctx, cursor, func(string) bool { return true }, true)
	if e != nil || n != 128 || d != 128 || !done {
		t.Fatal(cursor, n, d, done, e)
	}
	counts, e := b.Counters(ctx)
	if e != nil || counts["pending"] != 0 || counts["purged"] != 256 {
		t.Fatal(counts, e)
	}
}

func TestSpinePageCleanupResumesInsideFrameAtByteBudget(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	work := make([]Work, 4)
	for i := range work {
		work[i] = Work{URL: "http://keep.test/a", Origin: "http://keep.test", Site: "keep.test"}
	}
	pages, e := s.Append(ctx, "input", work)
	if e != nil {
		t.Fatal(e)
	}
	// Large metadata-only failure strings exercise the byte bound without bodies.
	output, e := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work[0].URL}, Error: strings.Repeat("x", 3<<20)}, types.FetcherResponseType)
	if e != nil {
		t.Fatal(e)
	}
	for i := range work {
		if e = b.SaveDelivery(ctx, int64(pages[0].Sequence), i, fmt.Sprintf("delivery-%d", i), []types.Message{output}); e != nil {
			t.Fatal(e)
		}
	}
	cursor, n, _, _, done, e := b.Cleanup(ctx, 0, func(string) bool { return false }, true)
	if e != nil || n != 2 || done || cursor&127 != 1 {
		t.Fatal(cursor, n, done, e)
	}
	cursor, n, _, _, done, e = b.Cleanup(ctx, cursor, func(string) bool { return false }, true)
	if e != nil || n != 2 || !done {
		t.Fatal(cursor, n, done, e)
	}
	// Cancelled passes cannot advance either cursor or counters.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if c, n, _, _, done, e := b.Cleanup(cancelled, 0, func(string) bool { return true }, true); !errors.Is(e, context.Canceled) || c != 0 || n != 0 || done {
		t.Fatal(c, n, done, e)
	}
}
