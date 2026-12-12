package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestNativeOriginExpiryKeepsCooldownAfterCounterExpirationAndRejectsStaleDeadline(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	base := time.Unix(100, 0)
	state := nativeHTTPOrigin{Origin: "http://cooldown.test", Failures: 1, ExpiresAt: base.Add(time.Second).UnixNano(), Until: base.Add(10 * time.Second).UnixNano()}
	write := func(st nativeHTTPOrigin) {
		t.Helper()
		if e := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error { return s.setNativeOriginState(v, b, st) }}).err; e != nil {
			t.Fatal(e)
		}
	}
	write(state)
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(2*time.Second), 128); e != nil || n != 0 {
		t.Fatal("counter expiry removed cooldown", n, e)
	}
	// A later observation may clear an expired failure count while its previous
	// cooldown remains in force. That hold must itself survive restart.
	state.Failures = 0
	state.ExpiresAt = 0
	write(state)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	raw, c, err := s.readGet(nativeHTTPOriginKey(state.Origin))
	if err != nil {
		t.Fatal(err)
	}
	var retained nativeHTTPOrigin
	err = json.Unmarshal(raw, &retained)
	c.Close()
	if err != nil || retained.Until != state.Until {
		t.Fatal("restart lost independent hold", retained, err)
	}
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(9*time.Second), 128); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(11*time.Second), 1); e != nil || n != 1 {
		t.Fatal("due origin not physically retired", n, e)
	}
	if _, c, e := s.readGet(nativeHTTPOriginKey(state.Origin)); !errors.Is(e, pebble.ErrNotFound) {
		if c != nil {
			c.Close()
		}
		t.Fatal(e)
	}
	// A stale index cannot erase a refreshed failure window.
	state.Failures = 1
	state.ExpiresAt = base.Add(20 * time.Second).UnixNano()
	state.Until = 0
	stale := nativeOriginExpiryKey(state)
	write(state)
	state.ExpiresAt = base.Add(30 * time.Second).UnixNano()
	write(state)
	if e := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error { return preparedURLSet(v, b, stale, []byte(state.Origin)) }}).err; e != nil {
		t.Fatal(e)
	}
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(25*time.Second), 128); e != nil || n != 0 {
		t.Fatal("stale expiry removed refreshed origin", n, e)
	}
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(31*time.Second), 128); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	// Permanent counters remain even after a long time.
	state.ExpiresAt = 0
	write(state)
	if n, e := s.ExpireHTTPOrigins(ctx, base.Add(100*time.Hour), 128); e != nil || n != 0 {
		t.Fatal("permanent failure history expired", n, e)
	}
}

func TestNativeOriginExpiryOrphanIsIncludedInProtectionVerification(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	origin := "http://blocked.test"
	key := nativeOriginExpiryKey(nativeHTTPOrigin{Origin: origin, Until: 100})
	if e := s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error { return preparedURLSet(v, b, key, []byte(origin)) }}).err; e != nil {
		t.Fatal(e)
	}
	match := func(u string) bool { return u == origin }
	if e := s.cleanHTTPOrigins(ctx, match, false); e == nil {
		t.Fatal("orphan expiry escaped verification")
	}
	if e := s.cleanHTTPOrigins(ctx, match, true); e != nil {
		t.Fatal(e)
	}
	if e := s.cleanHTTPOrigins(ctx, match, false); e != nil {
		t.Fatal(e)
	}
}
