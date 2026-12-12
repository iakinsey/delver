package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

func TestReplayDetectorRecordsBoundedResumeAndAllowlist(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.update(func(tx *badger.Txn) error {
		for i := 0; i < 260; i++ {
			if err := write(tx, fmt.Sprintf("repeated/source/%020d", i), repeatedPage{ID: int64(i) + 9007199254740993, URI: fmt.Sprintf("https://allowed.test/%d", i)}); err != nil {
				return err
			}
		}
		if err := write(tx, "body/forbidden", map[string]string{"text": "synthetic body must not export"}); err != nil {
			return err
		}
		return write(tx, "features/ngram", []string{"synthetic", "ngrams"})
	})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	cursor := ""
	for pass := 0; pass < 3; pass++ {
		page, err := s.ReplayDetectorRecords(context.Background(), cursor, 128, func(string) bool { return false }, func(row ReplayDetectorRecord) error {
			var p repeatedPage
			if err := json.Unmarshal(row.Value, &p); err != nil {
				return err
			}
			if p.ID != int64(count)+9007199254740993 {
				t.Fatal("large identity or ordering changed")
			}
			count++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		expected := 128
		if pass == 2 {
			expected = 4
		}
		if page.Records != expected || page.Complete != (pass == 2) {
			t.Fatal("unbounded or premature page", page.Records, page.Complete)
		}
		cursor = page.After
		// Seeking must not require the previous record to remain present.
		if err = s.update(func(tx *badger.Txn) error { return tx.Delete([]byte(cursor)) }); err != nil {
			t.Fatal(err)
		}
	}
	if count != 260 {
		t.Fatal("allowlist lost or added records", count)
	}
}
func TestReplayDetectorRecordsRejectUnknownFieldsAndBlockedKeys(t *testing.T) {
	for _, mode := range []string{"unknown", "blocked-key", "blocked-value"} {
		t.Run(mode, func(t *testing.T) {
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			key := "repeated/page/page"
			value := interface{}(repeatedPage{ID: 1, URI: "https://allowed.test/"})
			switch mode {
			case "unknown":
				value = map[string]interface{}{"id": 1, "text": "undeclared synthetic text"}
			case "blocked-key":
				key = "trap/allow/blocked.test"
				value = true
			case "blocked-value":
				value = repeatedPage{ID: 1, URI: "https://blocked.test/"}
			}
			if err = s.update(func(tx *badger.Txn) error { return write(tx, key, value) }); err != nil {
				t.Fatal(err)
			}
			visited := false
			_, err = s.ReplayDetectorRecords(context.Background(), "", 128, func(uri string) bool {
				return uri == "http://blocked.test" || uri == "http://blocked.test/" || uri == "https://blocked.test/"
			}, func(ReplayDetectorRecord) error { visited = true; return nil })
			if err == nil || visited {
				t.Fatal("unsafe detector record exported", err)
			}
			if mode != "unknown" && !errors.Is(err, protection.ErrBlocked) {
				t.Fatal("policy rejection lost", err)
			}
		})
	}
}

func TestReplayDetectorRejectsUndeclaredNestedProfileFields(t *testing.T) {
	raw := []byte(`{"id":"family","prototype":{"uri":"https://safe.test/","body_text":"undeclared synthetic body"}}`)
	if err := ValidateReplayDetectorRecord("repeated/family/family", raw); err == nil {
		t.Fatal("custom profile decoder bypassed schema rejection")
	}
}

func TestReplayDetectorOwnsDecodedCallbackBytes(t *testing.T) {
	for _, key := range []string{"repeated/band/00/hash/family", "repeated/family/family"} {
		borrowed := []byte(`{"id":"family"}`)
		want := string(borrowed)
		owned, err := replayDecodedCopy(key, borrowed)
		if err != nil {
			t.Fatal(err)
		}
		for i := range borrowed {
			borrowed[i] = 'x'
		}
		if string(owned) != want {
			t.Fatal("exported record aliases callback bytes")
		}
	}
}
