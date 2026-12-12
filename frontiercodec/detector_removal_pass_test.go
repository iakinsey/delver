package frontiercodec

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestCompactDetectorRemovalBoundedReplayAndVerification(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	for i := 0; i < 140; i++ {
		key := fmt.Sprintf("repeated/site/%03d.test", i)
		reader[key] = []byte(`{"source":"https://blocked.test/page"}`)
		reader["native/repeated-host-routing/"+fmt.Sprintf("%03d.test", i)] = []byte(`"repeated"`)
	}
	reader["trap/gateway/safe.test"] = []byte(`{"source":"https://safe.test/","destination":"https://blocked.test/"}`)
	reader["repeated/site/untouched.test"] = []byte(`{"uri":"https://safe.test/"}`)
	reader["family/untouched/part/body"] = []byte("not ordinary metadata")
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	for verify := false; ; verify = true {
		var cursor CompactDetectorCursor
		for passes := 0; ; passes++ {
			if passes > 100 {
				t.Fatal("cleanup failed to finish")
			}
			pass, err := PrepareCompactDetectorRemovalPass(ctx, reader, cursor, match, verify)
			if err != nil {
				t.Fatal(err)
			}
			if pass.Scanned > 64 || len(pass.Mutations) > 128 {
				t.Fatal("unbounded ordinary cleanup", pass.Scanned, len(pass.Mutations))
			}
			retry, err := PrepareCompactDetectorRemovalPass(ctx, reader, cursor, match, verify)
			if err != nil || !reflect.DeepEqual(pass, retry) {
				t.Fatal("preparation changed input or retry", err)
			}
			for _, row := range pass.Mutations {
				if row.Delete {
					delete(reader, string(row.Key))
				} else {
					reader[string(row.Key)] = bytes.Clone(row.Value)
				}
			}
			cursor = pass.Cursor
			if pass.Complete {
				break
			}
		}
		if verify {
			break
		}
	}
	if len(reader) != 4 || len(reader["native/evidence-routing"]) == 0 || len(reader["repeated/site/untouched.test"]) == 0 || len(reader["family/untouched/part/body"]) == 0 {
		t.Fatal("ordinary cleanup removed unrelated records or left routing copies", len(reader))
	}
	if strings.Contains(string(reader["trap/gateway/safe.test"]), "blocked.test") {
		t.Fatal("gateway retained blocked destination")
	}
}

func TestCompactDetectorRemovalRejectsInvalidInputWithoutEffects(t *testing.T) {
	ctx := context.Background()
	match := func(string) bool { return true }
	reader := codecScopeReader{"trap/allow/blocked.test": []byte(`true`)}
	if pass, err := PrepareCompactDetectorRemovalPass(ctx, reader, CompactDetectorCursor{}, match, true); err == nil || len(pass.Mutations) != 0 {
		t.Fatal("verification silently cleaned matched data", err)
	}
	for _, cursor := range []CompactDetectorCursor{{Prefix: -1}, {Prefix: len(ordinaryDetectorPrefixes) + 1}, {After: []byte("trap/blocked/not-allow")}, {Prefix: len(ordinaryDetectorPrefixes), After: []byte("invalid")}} {
		if pass, err := PrepareCompactDetectorRemovalPass(ctx, reader, cursor, match, false); err == nil || len(pass.Mutations) != 0 {
			t.Fatal("invalid cursor produced effects", cursor, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if pass, err := PrepareCompactDetectorRemovalPass(cancelled, reader, CompactDetectorCursor{}, match, false); err == nil || len(pass.Mutations) != 0 {
		t.Fatal("cancelled pass produced effects", err)
	}
	reader["trap/allow/blocked.test"] = []byte(`invalid json`)
	// Matching key is enough to delete an invalid value, but malformed data on
	// an unrelated key must remain an explicit error, not silently disappear.
	if _, err := PrepareCompactDetectorRemovalPass(ctx, reader, CompactDetectorCursor{}, func(string) bool { return false }, false); err == nil {
		t.Fatal("malformed unrelated record accepted")
	}
}
