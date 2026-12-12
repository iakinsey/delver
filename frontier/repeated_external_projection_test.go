package frontier

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

func TestExternalRepeatedProjectionReceiptSurvivesChangedHydrationAndRestart(t *testing.T) {
	settings := repetition.Default()
	params := StoreParams{Path: t.TempDir(), RepeatedPages: &settings}
	s, err := OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var initial int64
	if err = s.view(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/revision", &initial) }); err != nil {
		t.Fatal(err)
	}
	input := RepeatedProjectionDelivery{ID: "native/source/shard-0/1", InputDigest: strings.Repeat("a", 64), Update: repetition.Update{Families: []repetition.Family{{ID: "family", Sites: 3}}}}
	if err = s.AppendRepeatedProjections(ctx, []RepeatedProjectionDelivery{input}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	input.Update.Families[0].Sites = 4
	if err = s.AppendRepeatedProjections(ctx, []RepeatedProjectionDelivery{input}); err != nil {
		t.Fatal("replay of original input rejected changed hydration", err)
	}
	if err = s.view(func(tx *badger.Txn) error {
		var revision int64
		if err := read(tx, "repeated/revision", &revision); err != nil {
			return err
		}
		if revision != initial+1 {
			t.Fatal("replay assigned another report revision", revision)
		}
		var u repetition.Update
		if err := read(tx, fmt.Sprintf("repeated/projection/%020d", initial+1), &u); err != nil {
			return err
		}
		if len(u.Families) != 1 || u.Families[0].Sites != 3 {
			t.Fatal("replay rewrote pinned projection", u)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	input.InputDigest = strings.Repeat("b", 64)
	if err = s.AppendRepeatedProjections(ctx, []RepeatedProjectionDelivery{input}); err == nil {
		t.Fatal("changed upstream bytes accepted")
	}
}
