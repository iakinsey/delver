package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestCoolingOriginDoesNotHideSiblingOrReturnAfterHeadChange(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			engine, err := openEngine(kind, path, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			model := HotCold{engine}
			rows := make([]Pending, 0, 101)
			for i := int64(1); i <= 100; i++ {
				rows = append(rows, Pending{ID: i, URI: fmt.Sprintf("https://busy.example.com/%d", i), Origin: "https://busy.example.com", Site: "example.com", Queued: true, Orders: map[string][]byte{"b": number(uint64(i)), "d": number(uint64(101 - i)), "h": number(uint64(i)), "t": number(uint64(i))}, Payload: []byte(`{}`)})
			}
			sibling := Pending{ID: 101, URI: "https://ready.example.com/", Origin: "https://ready.example.com", Site: "example.com", Queued: true, Orders: map[string][]byte{"b": number(101), "d": number(101), "h": number(101), "t": number(101)}, Payload: []byte(`{}`)}
			rows = append(rows, sibling)
			if err = model.Apply(ctx, rows); err != nil {
				t.Fatal(err)
			}
			if err = model.DelayOrigin(ctx, rows[0].Origin, 100); err != nil {
				t.Fatal(err)
			}
			rows[0].Queued = false
			if err = model.Apply(ctx, rows[:1]); err != nil {
				t.Fatal(err)
			}
			for _, strategy := range []string{"b", "d", "h", "t"} {
				heads, _, err := model.HeadPage(ctx, 0, strategy, nil, func(string) bool { return true })
				if err != nil || len(heads) != 1 || heads[0].ID != 101 {
					t.Fatalf("cooling prefix leaked/hid sibling: %s %+v %v", strategy, heads, err)
				}
			}
			if err = engine.Close(); err != nil {
				t.Fatal(err)
			}
			engine, err = openEngine(kind, path, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			model = HotCold{engine}
			if n, err := model.AdvanceDue(ctx, 99, 1); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			if n, err := model.AdvanceDue(ctx, 100, 1); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			heads, _, err := model.HeadPage(ctx, 0, "b", nil, func(string) bool { return true })
			if err != nil || len(heads) != 2 || heads[0].ID != 2 {
				t.Fatalf("restart wake did not restore current head: %+v %v", heads, err)
			}
			if n, err := model.AdvanceDue(ctx, 100, 1); err != nil || n != 0 {
				t.Fatal("duplicate wake", n, err)
			}
		})
	}
}
