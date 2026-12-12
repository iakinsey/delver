package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

type codecScopeReader map[string][]byte

func (r codecScopeReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if raw, ok := r[string(key)]; ok {
		return bytes.Clone(raw), nil
	}
	return nil, ErrNotFound
}
func (r codecScopeReader) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rows []Record
	for key, value := range r {
		if strings.HasPrefix(key, string(prefix)) && (len(after) == 0 || key > string(after)) {
			rows = append(rows, Record{[]byte(key), bytes.Clone(value)})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func TestCompactEvidencePreparationHasNoPublicationBoundary(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	analyzer := frontier.EvidenceAnalyzer{Repeated: repetition.Default(), Epoch: "scope", Clock: func() time.Time { return time.Unix(1800000000, 0) }}
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	for step := 0; step < 3; step++ {
		profile := repetition.Profile{URI: fmt.Sprintf("https://site-%d.test/page", step), Site: fmt.Sprintf("site-%d.test", step), Event: fmt.Sprint(step), Timestamp: int64(step + 1), Structure: signature, Text: signature, Destinations: repetition.DestinationVector{}}
		var tx frontier.EvidenceTransaction
		rows, err := PrepareCompactEvidence(ctx, reader, fmt.Sprint(step), EvidenceCallbacks{
			AllocateSourceID: func(string, string) (int64, error) { return int64(9007199254740993 + step), nil },
			MarkRouting:      func() error { return tx.Increment("test/routing", 1) },
			Project:          func(u repetition.Update) error { return tx.Write("test/project/"+profile.Site, u) },
		}, func(value frontier.EvidenceTransaction) error {
			tx = value
			return analyzer.ObserveRepeated(tx, profile, "", true, 0)
		})
		if err != nil {
			t.Fatal(step, err)
		}
		if _, err := reader.Get(ctx, []byte("repeated/site/"+profile.Site)); err != ErrNotFound {
			t.Fatal("preparation published before its owner", err)
		}
		if len(rows) == 0 {
			t.Fatal("no prepared effects")
		}
		compact := false
		for i, row := range rows {
			if i > 0 && bytes.Compare(rows[i-1].Key, row.Key) >= 0 {
				t.Fatal("mutation order is not stable")
			}
			compact = compact || bytes.HasSuffix(row.Key, []byte("/compact-repeated"))
			if row.Delete {
				delete(reader, string(row.Key))
			} else {
				reader[string(row.Key)] = bytes.Clone(row.Value)
			}
		}
		if !compact {
			t.Fatal("compact family frame was not reused")
		}
		check := newEvidenceTransaction(ctx, evidenceCodecReader{reader}, "check")
		check.frames = true
		var state repetition.SiteState
		if err := check.Read("repeated/site/"+profile.Site, &state); err != nil {
			t.Fatal(err)
		}
		var page repetition.PageState
		if err := check.Read(fmt.Sprintf("repeated/source/%020d", 9007199254740993+step), &page); err != nil {
			t.Fatal(err)
		}
		if page.ID != int64(9007199254740993+step) {
			t.Fatal("source identity lost precision", page.ID)
		}
	}
}

func TestCompactEvidencePreparationDropsFailedAndCancelledWrites(t *testing.T) {
	reader := codecScopeReader{}
	sentinel := errors.New("controlled preparation failure")
	rows, err := PrepareCompactEvidence(context.Background(), reader, "failed", EvidenceCallbacks{}, func(tx frontier.EvidenceTransaction) error {
		if err := tx.Write("ordinary", true); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) || rows != nil || len(reader) != 0 {
		t.Fatal("failed preparation escaped", rows, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows, err = PrepareCompactEvidence(ctx, reader, "cancelled", EvidenceCallbacks{}, func(tx frontier.EvidenceTransaction) error {
		if err := tx.Write("ordinary", true); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || rows != nil || len(reader) != 0 {
		t.Fatal("cancelled preparation escaped", rows, err)
	}
}
