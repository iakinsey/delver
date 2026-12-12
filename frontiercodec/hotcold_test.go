package frontiercodec

import (
	"context"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestHotColdHeadAdvanceAndStableIdentities(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "shard"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			model := HotCold{e}
			ctx := context.Background()
			makeRow := func(id int64, origin string) Pending {
				key := make([]byte, 8)
				binary.BigEndian.PutUint64(key, uint64(id))
				return Pending{ID: id, URI: fmt.Sprintf("%s/%d", origin, id), Origin: origin, Site: "example.com", Generation: "generation-1", Queued: true, Orders: map[string][]byte{"b": key}, Payload: []byte(`{"kind":"metadata"}`)}
			}
			a, b, c := makeRow(1, "https://busy.example.com"), makeRow(2, "https://busy.example.com"), makeRow(3, "https://ready.example.com")
			if err = model.Apply(ctx, []Pending{a, b, c}); err != nil {
				t.Fatal(err)
			}
			heads, _, err := model.HeadPage(ctx, 0, "b", nil, func(origin string) bool { return origin == c.Origin })
			if err != nil || len(heads) != 1 || heads[0].ID != 3 {
				t.Fatal(heads, err)
			}
			a.Queued = false
			if err = model.Apply(ctx, []Pending{a}); err != nil {
				t.Fatal(err)
			}
			heads, _, err = model.HeadPage(ctx, 0, "b", nil, func(string) bool { return true })
			if err != nil || len(heads) != 2 || heads[0].ID != 2 {
				t.Fatal(heads, err)
			}
			conflict := c
			conflict.ID = 4
			if err = model.Apply(ctx, []Pending{conflict}); err == nil {
				t.Fatal("duplicate URI gained a second ID")
			}
			conflict = b
			conflict.URI = "https://different.example.com/"
			if err = model.Apply(ctx, []Pending{conflict}); err == nil {
				t.Fatal("ID reassigned")
			}
			heads, _, err = model.HeadPage(ctx, 0, "b", nil, func(string) bool { return true })
			if err != nil || len(heads) != 2 {
				t.Fatal("failed batch changed committed state", heads, err)
			}
		})
	}
}

type countedExactReads struct {
	Engine
	reads int
}

func (e *countedExactReads) Get(ctx context.Context, key []byte) ([]byte, error) {
	if strings.HasPrefix(string(key), "exact/") {
		e.reads++
	}
	return e.Engine.Get(ctx, key)
}
func TestHotColdKnownIDDoesNotRepeatURLInterning(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			counted := &countedExactReads{Engine: e}
			model := HotCold{counted}
			ctx := context.Background()
			row := Pending{ID: 1, URI: "https://a.example.com/", Origin: "https://a.example.com", Site: "example.com", Queued: true, Orders: map[string][]byte{"b": number(1)}, Payload: []byte(`{"last_failure":"connection"}`)}
			if err = model.Apply(ctx, []Pending{row}); err != nil {
				t.Fatal(err)
			}
			if counted.reads == 0 {
				t.Fatal("new URL did not check exact lookup")
			}
			before := counted.reads
			row.Payload = []byte(`{"last_failure":"timeout"}`)
			if err = model.Apply(ctx, []Pending{row}); err != nil {
				t.Fatal(err)
			}
			if counted.reads != before {
				t.Fatal("known ID repeated URL interning")
			}
			changed := row
			changed.Site = "different.example"
			if err = model.Apply(ctx, []Pending{changed}); err == nil {
				t.Fatal("site identity changed silently")
			}
		})
	}
}
