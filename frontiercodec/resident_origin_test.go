package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestResidentOriginPacingExpiresWithinSameAdmissionEpochAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	e, err := OpenPebble(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := checkedPolicy(t)
	initial := []ResidentChange{residentLifecycleChange(t, 1, "https://a.test/first", "pending"), residentLifecycleChange(t, 2, "https://a.test/next", "pending"), residentLifecycleChange(t, 3, "https://sub.a.test/sibling", "pending")}
	rows := []Pending{initial[0].Row, initial[1].Row, initial[2].Row}
	if err = ImportResidentRecords(ctx, e, "cold", rows, p); err != nil {
		t.Fatal(err)
	}
	open := func() *ResidentShard {
		r, err := OpenResidentRequestOwner(ctx, e, strings.Repeat("a", 64), initial, 32<<20, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	defer func() { r.Close() }()
	next := residentLifecycleChange(t, 1, initial[0].Row.URI, "reserved")
	next.Origin = &ResidentOriginChange{Origin: "https://a.test", Site: "a.test", PaceUntil: 200, CoolUntil: 300, Failures: 2}
	if err = r.Apply(ctx, "reserve-with-pacing", []ResidentChange{next}); err != nil {
		t.Fatal(err)
	}
	heads, err := r.SelectAt(ctx, "b", 0, 128, 1, 250, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 3 {
		t.Fatal("cooling origin hid ready sibling", heads, err)
	}
	heads, err = r.SelectAt(ctx, "b", 0, 128, 1, 300, func(string) bool { return true })
	if err != nil || len(heads) != 2 {
		t.Fatal("expired pacing did not wake in same epoch", heads, err)
	}
	r.Close()
	r = open()
	status, err := r.OriginStatus(ctx, "https://a.test")
	if err != nil || status.Revision != 1 || status.Failures != 2 || status.PaceUntil != 200 || status.CoolUntil != 300 {
		t.Fatal("pacing/cooldown recovery changed", status, err)
	}
	stale := residentLifecycleChange(t, 2, initial[1].Row.URI, "reserved")
	stale.Origin = &ResidentOriginChange{Origin: "https://a.test", Site: "a.test", PaceUntil: 400, ExpectedRevision: 0}
	if err = r.Apply(ctx, "stale-origin-version", []ResidentChange{stale}); !errors.Is(err, ErrReadChanged) {
		t.Fatal("stale origin state overwrote cooldown", err)
	}
	status, err = r.OriginStatus(ctx, "https://a.test")
	if err != nil || status.CoolUntil != 300 || status.Revision != 1 {
		t.Fatal(status, err)
	}
}
