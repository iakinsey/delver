package frontiercodec

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestEvidenceTypedTrapReadMatchesExportAndPendingReplacement(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			engine, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			ctx := context.Background()
			key := "trap/family/typed-read"
			want := trap.Family{ID: "typed-read", Signature: []uint64{0, 1<<54 + 3, ^uint64(0)}, URLs: []uint64{}, Patterns: nil, SitePatterns: map[string][]uint64{"nil": nil, "empty": {}, "large": {^uint64(0)}}, Observations: []trap.Measurement{{URI: "https://synthetic.test/", Site: "synthetic.test", Links: 7, Novelty: .5}}, Destinations: []string{}}
			if _, err = (FamilyParts{engine}).ApplyTrap(ctx, key, want, "", "initial"); err != nil {
				t.Fatal(err)
			}
			tx := newEvidenceTransaction(ctx, engine, "replace")
			var got trap.Family
			if err = tx.Read(key, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("typed read changed evidence", got, err)
			}
			var raw json.RawMessage
			if err = tx.Read(key, &raw); err != nil {
				t.Fatal(err)
			}
			var exported trap.Family
			if err = json.Unmarshal(raw, &exported); err != nil || !reflect.DeepEqual(exported, want) {
				t.Fatal("generic export differs", err)
			}
			want.Observations[0].Links = 11
			if err = tx.Write(key, want); err != nil {
				t.Fatal(err)
			}
			if err = tx.Read(key, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("pending replacement lost", got, err)
			}
			if err = tx.Seal(); err != nil {
				t.Fatal(err)
			}
			if err = tx.buffer.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			got, _, err = (FamilyParts{engine}).LoadTrap(ctx, key)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("committed replacement changed evidence", got, err)
			}
		})
	}
}
