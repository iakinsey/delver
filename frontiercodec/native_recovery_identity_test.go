package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

func TestRecoveryIndexBootstrapJoinsColdIdentity(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 1, 16<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	owner := m.Owners[0]
	var rows []Pending
	for i, state := range []string{"pending", "reserved", "dispatched", "retry_wait", "trap_parked", "completed"} {
		c := frontiermodel.Candidate{State: state, Sequence: int64(i + 1), Request: message.FetcherRequest{URI: fmt.Sprintf("https://origin%d.example.test/path", i)}}
		if state == "completed" {
			c.Terminal = 1
		}
		if state == "retry_wait" {
			c.NextAttempt = 123456
		}
		row, err := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: c})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err = l.WithOwner(owner, func(e Engine) error { return (HotCold{e}).Apply(ctx, rows) }); err != nil {
		t.Fatal(err)
	}
	if err = l.RebuildNativeCounts(ctx, owner, nil); err != nil {
		t.Fatal(err)
	}
	for prefix, want := range map[string]int{"native/active/": 2, "native/reserved/": 1, "native/retry/": 1, "native/parked/": 1} {
		if err = l.WithReadView(ctx, owner, func(r Reader) error {
			records, err := r.Scan(ctx, []byte(prefix), nil, 128)
			if err != nil {
				return err
			}
			if len(records) != want {
				return fmt.Errorf("%s count %d != %d", prefix, len(records), want)
			}
			for _, record := range records {
				var head Head
				if err = json.Unmarshal(record.Value, &head); err != nil {
					return err
				}
				original := rows[head.ID-1]
				if head.Origin != original.Origin || head.Site != site.Key(original.URI) {
					return fmt.Errorf("%s lost cold HTTP origin/site", prefix)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
