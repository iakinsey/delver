package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedPartsPreserveSharedCalculationAndPrototypeReads(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			e, err := openEngine(kind, path, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { e.Close() }()
			ctx := context.Background()
			settings := repetition.Default()
			want := repetition.FamilyState{Bucket: "bucket", Family: repetition.Family{ID: "family", Exempt: true}, Prototype: repetition.Profile{URI: "https://prototype.test/", Structure: []uint64{1, 2, 3}, Text: []uint64{0, ^uint64(0)}}}
			raw, _ := json.Marshal(want)
			if _, err = (FamilyParts{e}).Apply(ctx, "repeated/family/family", raw, "", "initial"); err != nil {
				t.Fatal(err)
			}
			for step := 0; step < 45; step++ {
				if step == 25 {
					if err = e.Close(); err != nil {
						t.Fatal(err)
					}
					e, err = openEngine(kind, path, 16<<20)
					if err != nil {
						t.Fatal(err)
					}
				}
				s := FamilyParts{e}
				epoch := "initial"
				if step >= 30 {
					epoch = "new"
				}
				p := repetition.Profile{Site: fmt.Sprintf("site-%d.test", step%7), URI: fmt.Sprintf("https://site-%d.test/%d", step%7, step), Timestamp: int64(step + 9007199254740993), Event: fmt.Sprint(step)}
				want = repetition.ObserveFamily(want, p, epoch, settings)
				prepared, err := s.PrepareRepeatedAdvance(ctx, "repeated/family/family", p, epoch, settings)
				if err != nil || !reflect.DeepEqual(prepared.Family, want) {
					t.Fatal("prepared measurement changed", step, err)
				}
				op := fmt.Sprintf("event-%d", step)
				for replay := 0; replay < 2; replay++ {
					if _, err = s.CommitRepeatedAdvance(ctx, "repeated/family/family", op, prepared); err != nil {
						t.Fatal(err)
					}
				}
				got, _, err := s.LoadRepeated(ctx, "repeated/family/family")
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatal("stored repeated evidence changed", step, err)
				}
			}
			counted := &familyPointReads{Engine: e}
			s := FamilyParts{counted}
			prototype, err := s.RepeatedPrototype(ctx, "repeated/family/family")
			if err != nil || !reflect.DeepEqual(prototype, want.Prototype) || counted.parts != 1 {
				t.Fatal("prototype loaded unrelated evidence", counted.parts, err)
			}
		})
	}
}
