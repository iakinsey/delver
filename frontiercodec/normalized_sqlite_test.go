package frontiercodec

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizedHeadsCooldownSiblingAndAdvancement(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shard")
	db, err := OpenSQLite(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PrepareNormalized(ctx); err != nil {
		t.Fatal(err)
	}
	makeRow := func(id int64, origin string) Pending {
		key := make([]byte, 8)
		binary.BigEndian.PutUint64(key, uint64(id))
		return Pending{ID: id, URI: origin + "/" + string(rune('a'+id)), Origin: origin, Site: "example.com", Generation: "generation-1", Queued: true, Orders: map[string][]byte{"b": key, "h": key}, Payload: []byte(`{"depth":1}`)}
	}
	a, b, c := makeRow(1, "https://busy.example.com"), makeRow(2, "https://busy.example.com"), makeRow(3, "http://ready.example.com")
	if err = db.ApplyNormalized(ctx, []Pending{a, b, c}); err != nil {
		t.Fatal(err)
	}
	check := func(expected int64, now int64, admit func(string) bool) {
		t.Helper()
		rows, e := db.Heads(ctx, 0, "b", now, 1, admit)
		if e != nil || len(rows) != 1 || rows[0].ID != expected {
			t.Fatal(rows, e)
		}
	}
	check(3, 0, func(origin string) bool { return origin == c.Origin })
	if err = db.DelayOrigin(ctx, a.Origin, 100); err != nil {
		t.Fatal(err)
	}
	check(3, 99, func(string) bool { return true })
	check(1, 100, func(string) bool { return true })
	a.Queued = false
	if err = db.ApplyNormalized(ctx, []Pending{a}); err != nil {
		t.Fatal(err)
	}
	check(2, 100, func(string) bool { return true })
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenSQLite(path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check(2, 100, func(string) bool { return true })
	c.ID = 4
	if err = db.ApplyNormalized(ctx, []Pending{c}); err == nil {
		t.Fatal("same URL acquired a second ID")
	}
	b.URI = "https://different.example.com/"
	if err = db.ApplyNormalized(ctx, []Pending{b}); err == nil {
		t.Fatal("stable ID reassigned")
	}
	check(2, 100, func(string) bool { return true })
}

func TestNormalizedReadinessIsIndexedAndNewHeadsInheritDelay(t *testing.T) {
	ctx := context.Background()
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.PrepareNormalized(ctx); err != nil {
		t.Fatal(err)
	}
	origin := "https://busy.example.com"
	// Cooldowns can precede the first queued URL (for example, a redirect origin).
	if err = db.DelayOrigin(ctx, origin, 100); err != nil {
		t.Fatal(err)
	}
	row := Pending{ID: 1, URI: origin + "/first", Origin: origin, Site: "example.com", Queued: true, Orders: map[string][]byte{"b": number(1)}, Payload: []byte(`{}`)}
	sibling := row
	sibling.ID = 2
	sibling.URI = "https://ready.example.com/"
	sibling.Origin = "https://ready.example.com"
	sibling.Orders = map[string][]byte{"b": number(2)}
	if err = db.ApplyNormalized(ctx, []Pending{row, sibling}); err != nil {
		t.Fatal(err)
	}
	row.Queued = false
	if err = db.ApplyNormalized(ctx, []Pending{row}); err != nil {
		t.Fatal(err)
	}
	row.ID = 3
	row.URI = origin + "/replacement"
	row.Queued = true
	if err = db.ApplyNormalized(ctx, []Pending{row}); err != nil {
		t.Fatal(err)
	}
	heads, _, err := db.HeadPage(ctx, 0, "b", 99, nil, 128, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 2 {
		t.Fatal("replacement woke a cooling origin", heads, err)
	}
	plans, err := db.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id,origin FROM heads WHERE class=? AND strategy=? AND ready=1 ORDER BY ordering,origin,id LIMIT 128", 0, "b")
	if err != nil {
		t.Fatal(err)
	}
	var descriptions string
	for plans.Next() {
		var a, b, c int
		var description string
		if err = plans.Scan(&a, &b, &c, &description); err != nil {
			t.Fatal(err)
		}
		descriptions += description
	}
	err = plans.Err()
	plans.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(descriptions, "ordered_heads") || !strings.Contains(descriptions, "ready=?") || strings.Contains(descriptions, "TEMP B-TREE") {
		t.Fatal("selection does not seek the ready-head index:", descriptions)
	}
	heads, _, err = db.HeadPage(ctx, 0, "b", 100, nil, 128, func(string) bool { return true })
	if err != nil || len(heads) != 2 {
		t.Fatal("due origin failed to wake", heads, err)
	}
}

func TestNormalizedKnownMetadataDoesNotRewriteOrigin(t *testing.T) {
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err = db.PrepareNormalized(ctx); err != nil {
		t.Fatal(err)
	}
	row := Pending{ID: 1, URI: "https://a.example.com/", Origin: "https://a.example.com", Site: "example.com", Queued: true, Orders: map[string][]byte{"b": number(1)}, Payload: []byte(`{"last_failure":"connection"}`)}
	if err = db.ApplyNormalized(ctx, []Pending{row}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(`CREATE TABLE origin_writes(n INTEGER);INSERT INTO origin_writes VALUES(0);CREATE TRIGGER count_origin_writes AFTER UPDATE ON origins BEGIN UPDATE origin_writes SET n=n+1;END;`); err != nil {
		t.Fatal(err)
	}
	row.Payload = []byte(`{"last_failure":"timeout"}`)
	if err = db.ApplyNormalized(ctx, []Pending{row}); err != nil {
		t.Fatal(err)
	}
	var writes int
	if err = db.db.QueryRow("SELECT n FROM origin_writes").Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("known metadata rewrote immutable origin %d times", writes)
	}
	changed := row
	changed.Site = "different.example"
	if err = db.ApplyNormalized(ctx, []Pending{changed}); err == nil {
		t.Fatal("site identity changed silently")
	}
	actual, err := db.LoadNormalized(ctx, 1)
	if err != nil || actual.Site != row.Site || string(actual.Payload) != string(row.Payload) {
		t.Fatal("identity rejection changed committed metadata", actual, err)
	}
}
