package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestResidentOwnersMoveActiveRequestsJournalAndFamilyEvidenceAndFenceOldHandles(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := context.Background()
			source := strings.Repeat("a", 64)
			manifest, err := NewManifest("pebble", source, count, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			l, err := Create(filepath.Join(t.TempDir(), "lab"), manifest)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			p := checkedPolicy(t)
			rows := []Pending{residentColdFixtureRow(t, 1, "https://source.test/one"), residentColdFixtureRow(t, 2, "https://sub.source.test/two")}
			owner, err := manifest.RouteCanonicalSite(rows[0].Site)
			if err != nil {
				t.Fatal(err)
			}
			e, err := l.ResidentOwner(owner)
			if err != nil {
				t.Fatal(err)
			}
			if err = ImportResidentRecords(ctx, e, "cold", rows, p); err != nil {
				t.Fatal(err)
			}
			initial := []ResidentChange{{Row: rows[0], State: "pending"}, {Row: rows[1], State: "pending"}}
			pool := NewResidentMemory(32 << 20)
			r, err := OpenResidentRequestOwner(ctx, e, source, initial, 32<<20, p, pool)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			current, err := r.Current(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			current.Record.Candidate.State = "reserved"
			after, err := CandidatePending(current.Record)
			if err != nil {
				t.Fatal(err)
			}
			change := ResidentChange{Row: after, State: "reserved"}
			version, err := r.ApplyRevision(ctx, "reserve", []ResidentChange{change})
			if err != nil || version != 1 {
				t.Fatal(version, err)
			}
			beforeRequest, err := r.CurrentRequest(ctx, rows[0].URI)
			if err != nil {
				t.Fatal(err)
			}
			familyKey := ""
			for i := 0; i < 4096; i++ {
				key := fmt.Sprintf("trap/family/owner-%d", i)
				route, err := manifest.RouteFamily(key)
				if err != nil {
					t.Fatal(err)
				}
				if route.Shard == owner.Shard {
					familyKey = key
					break
				}
			}
			if familyKey == "" {
				t.Fatal("no family routed to physical owner")
			}
			settings := trap.Default()
			family, err := OpenResidentTrapFamily(ctx, e, p, familyKey, residentTrapFixture(), settings)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = family.Observe(ctx, "observation", residentTrapObservation(1)); err != nil {
				t.Fatal(err)
			}
			var before TransferProof
			if err = l.WithOwner(owner, func(raw Engine) error { var err error; before, err = Walk(ctx, raw, nil); return err }); err != nil {
				t.Fatal(err)
			}
			next, proof, err := l.MoveShard(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if before != proof || next.Epoch != owner.Epoch+1 {
				t.Fatal("moved data/epoch changed", before, proof, next)
			}
			if _, err = r.ApplyRevision(ctx, "stale", []ResidentChange{change}); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale resident writer accepted", err)
			}
			if _, err = r.Select(ctx, "b", 0, 1, 1, func(string) bool { return true }); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale resident selector accepted", err)
			}
			if _, err = r.CurrentRequest(ctx, rows[0].URI); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale resident request owner accepted", err)
			}
			if _, err = family.Observe(ctx, "stale-family", residentTrapObservation(2)); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale family writer accepted", err)
			}
			if _, err = family.Snapshot(); !errors.Is(err, ErrStaleOwner) {
				t.Fatal("stale family snapshot accepted", err)
			}
			r.Close()
			if pool.Used() != 0 {
				t.Fatal("retired owner retained resident budget", pool.Used())
			}
			e, err = l.ResidentOwner(next)
			if err != nil {
				t.Fatal(err)
			}
			r2, err := OpenResidentRequestOwner(ctx, e, source, initial, 32<<20, p, pool)
			if err != nil {
				t.Fatal(err)
			}
			defer r2.Close()
			replay, err := r2.ApplyRevision(ctx, "reserve", []ResidentChange{change})
			if err != nil || replay != 1 {
				t.Fatal("moved publication receipt lost", replay, err)
			}
			current, err = r2.Current(ctx, 1)
			if err != nil || current.Revision != 1 || current.Record.Candidate.State != "reserved" {
				t.Fatal("moved materialization differs", current, err)
			}
			if !reflect.DeepEqual(current, beforeRequest) {
				t.Fatal("movement changed owned active request metadata")
			}
			heads, err := r2.Select(ctx, "b", 0, 1, 1, func(string) bool { return true })
			if err != nil || len(heads) != 1 || heads[0].ID != 2 {
				t.Fatal("sibling/pending ordering lost", heads, err)
			}
			restored, err := OpenResidentTrapFamily(ctx, e, p, familyKey, residentTrapFixture(), settings)
			if err != nil {
				t.Fatal(err)
			}
			expected := trap.AdvanceFamily(residentTrapFixture(), residentTrapObservation(1), &settings).Family
			actual, err := restored.Snapshot()
			if err != nil || !reflect.DeepEqual(actual, expected) {
				t.Fatal("moved family evidence changed", err)
			}
			current.Record.Candidate.State = "dispatched"
			after, err = CandidatePending(current.Record)
			if err != nil {
				t.Fatal(err)
			}
			if nextVersion, err := r2.ApplyRevision(ctx, "ack-after-move", []ResidentChange{{Row: after, State: "dispatched", ExpectedRevision: &version}}); err != nil || nextVersion != 2 {
				t.Fatal("new owner could not advance", nextVersion, err)
			}
		})
	}
}
