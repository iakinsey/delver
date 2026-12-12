package originfrontier

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
)

func TestSpineEvidenceReaderPinnedSnapshotAndDeletedSeekCursor(t *testing.T) {
	ctx := context.Background()
	db, err := pebble.Open(filepath.Join(t.TempDir(), "reader"), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch := db.NewBatch()
	for _, key := range []string{"band/a", "band/b", "band/d", "other/a"} {
		if err := batch.Set(spineEvidenceKey([]byte(key)), []byte(key), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	batch.Close()
	view := spineView{reader: newSpineReadView(db.NewSnapshot())}
	defer view.reader.release()
	reader := spineEvidenceReader{store: &SpineStore{db: db}, view: &view}
	staged := db.NewBatch()
	defer staged.Close()
	for _, row := range []struct{ key, value string }{{"band/b", ""}, {"band/c", "new"}, {"band/d", "changed"}} {
		var raw []byte
		if row.value != "" {
			raw = []byte(row.value)
		}
		if err := preparedURLSet(&view, staged, spineEvidenceKey([]byte(row.key)), raw); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := reader.Scan(ctx, []byte("band/"), nil, 3)
	if err != nil || len(rows) != 3 || string(rows[0].Key) != "band/a" || string(rows[1].Key) != "band/c" || string(rows[2].Value) != "changed" {
		t.Fatal("snapshot/staged merge changed order", rows, err)
	}
	rows[0].Value[0] = '!'
	if raw, err := reader.Get(ctx, []byte("band/a")); err != nil || string(raw) != "band/a" {
		t.Fatal("caller changed pinned storage", string(raw), err)
	}
	if _, err := reader.Get(ctx, []byte("band/b")); !errors.Is(err, codec.ErrNotFound) {
		t.Fatal("staged delete remained visible", err)
	}
	rows, err = reader.Scan(ctx, []byte("band/"), []byte("band/b"), 1)
	if err != nil || len(rows) != 1 || string(rows[0].Key) != "band/c" {
		t.Fatal("deleted cursor broke seek", rows, err)
	}
	// A later physical commit cannot alter this pinned preparation's base.
	if err := db.Set(spineEvidenceKey([]byte("band/a")), []byte("later"), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if raw, err := reader.Get(ctx, []byte("band/a")); err != nil || !bytes.Equal(raw, []byte("band/a")) {
		t.Fatal("reader lost its version", string(raw), err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reader.Scan(cancelled, nil, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	if _, err := reader.Scan(ctx, nil, nil, 129); err == nil {
		t.Fatal("unbounded scan admitted")
	}
}

func TestCompactEvidenceJoinsOneNativePreparationBatch(t *testing.T) {
	ctx := context.Background()
	db, err := pebble.Open(filepath.Join(t.TempDir(), "evidence"), &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	view := spineView{reader: newSpineReadView(db.NewSnapshot())}
	defer view.reader.release()
	store := &SpineStore{db: db}
	reader := spineEvidenceReader{store: store, view: &view}
	batch := db.NewBatch()
	defer batch.Close()
	analyzer := frontier.EvidenceAnalyzer{Repeated: repetition.Default(), Epoch: "native-owner"}
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	for step := 0; step < 3; step++ {
		profile := repetition.Profile{URI: fmt.Sprintf("https://site-%d.test/", step), Site: fmt.Sprintf("site-%d.test", step), Event: fmt.Sprint(step), Timestamp: int64(step + 1), Structure: signature, Text: signature, Destinations: repetition.DestinationVector{}}
		var tx frontier.EvidenceTransaction
		mutations, err := codec.PrepareCompactEvidence(ctx, reader, fmt.Sprint(step), codec.EvidenceCallbacks{
			AllocateSourceID: func(string, string) (int64, error) { return int64(9007199254740993 + step), nil },
			MarkRouting:      func() error { return tx.Increment("routing", 1) },
			Project:          func(u repetition.Update) error { return tx.Write("projection/"+profile.Site, u) },
		}, func(value frontier.EvidenceTransaction) error {
			tx = value
			return analyzer.ObserveRepeated(tx, profile, "", true, 0)
		})
		if err != nil {
			t.Fatal(step, err)
		}
		for _, row := range mutations {
			var raw []byte
			if !row.Delete {
				raw = row.Value
			}
			if err := preparedURLSet(&view, batch, spineEvidenceKey(row.Key), raw); err != nil {
				t.Fatal(err)
			}
		}
		if _, closer, err := db.Get(spineEvidenceKey([]byte("repeated/site/" + profile.Site))); err != pebble.ErrNotFound {
			if closer != nil {
				closer.Close()
			}
			t.Fatal("evidence became visible before native commit", err)
		}
	}
	var host repetition.SiteState
	var family repetition.FamilyState
	check := func(value frontier.EvidenceTransaction) error {
		if err := value.Read("repeated/site/site-2.test", &host); err != nil {
			return err
		}
		if host.Family == "" {
			return errors.New("third independent site did not confirm family")
		}
		return value.Read("repeated/family/"+host.Family, &family)
	}
	rows, err := codec.PrepareCompactEvidence(ctx, reader, "read-staged", codec.EvidenceCallbacks{}, check)
	if err != nil || len(rows) != 0 || family.SupportSites != 3 || !family.Confirmed {
		t.Fatal("grouped preparation lost cross-site evidence", len(rows), family.SupportSites, err)
	}
	if err := batch.Set([]byte("receipt"), []byte("three-observations"), nil); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}
	committed := spineView{reader: newSpineReadView(db.NewSnapshot())}
	defer committed.reader.release()
	rows, err = codec.PrepareCompactEvidence(ctx, spineEvidenceReader{store: store, view: &committed}, "read-committed", codec.EvidenceCallbacks{}, check)
	if err != nil || len(rows) != 0 || family.SupportSites != 3 {
		t.Fatal("one native commit did not retain complete evidence", len(rows), err)
	}
}
