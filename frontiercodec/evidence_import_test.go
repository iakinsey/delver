package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestDetectorImportRetainsIdentityAndBlocksPrematureActivation(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("1", 64), 4, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	policy := checkedPolicy(t)
	key := "repeated/family/family"
	family := repetition.FamilyState{Family: repetition.Family{ID: "family", Epoch: "epoch", SupportSites: 3}, Prototype: repetition.Profile{URI: "https://allowed.test/", Text: []uint64{^uint64(0)}}}
	raw, _ := json.Marshal(family)
	page, _ := json.Marshal(repetition.PageState{ID: 9007199254740993, URI: "https://allowed.test/", Site: "allowed.test", Family: "family", Epoch: "epoch"})
	rows := []frontier.ReplayDetectorRecord{{Key: key, Value: raw}, {Key: "repeated/source/00009007199254740993", Value: page}}
	for replay := 0; replay < 2; replay++ {
		if err = l.ImportDetectorPage(ctx, m.SourceSHA256, rows, policy); err != nil {
			t.Fatal(err)
		}
	}
	prep := l.prepareEvidence(m.Owners[0])
	tx := newEvidenceTransaction(ctx, prep, "inspect")
	var got repetition.PageState
	if err = tx.Read(rows[1].Key, &got); err != nil || got.ID != 9007199254740993 {
		prep.Close()
		t.Fatal("source identity lost", err)
	}
	prep.Close()
	if _, err = NewWorkerStore(ctx, l, frontier.StoreParams{}, policy, nil); err == nil || !strings.Contains(err.Error(), "activation") {
		t.Fatal("partial migration activated legacy adapter", err)
	}
	if err = l.ImportDetectorPage(ctx, strings.Repeat("2", 64), rows, policy); err == nil {
		t.Fatal("changed source accepted")
	}
}
func TestDetectorImportRejectsBlockedReferencesUnknownFieldsAndTTL(t *testing.T) {
	for _, kind := range []string{"blocked", "unknown", "expiry"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest("pebble", strings.Repeat("3", 64), 2, 32<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			policy := checkedPolicy(t)
			row := frontier.ReplayDetectorRecord{Key: "repeated/page/page", Value: json.RawMessage(`{"id":1,"uri":"https://blocked.test/"}`)}
			switch kind {
			case "blocked":
				if _, err = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			case "unknown":
				row.Value = json.RawMessage(`{"text":"undeclared synthetic body"}`)
			case "expiry":
				row.ExpiresAt = 1
			}
			if err = l.ImportDetectorPage(ctx, m.SourceSHA256, []frontier.ReplayDetectorRecord{row}, policy); err == nil {
				t.Fatal("unsupported/blocked record imported")
			}
			prep := l.prepareEvidence(m.Owners[0])
			defer prep.Close()
			if _, err = prep.Get(ctx, []byte(row.Key)); err != ErrNotFound {
				t.Fatal("rejected record written", err)
			}
		})
	}
}
