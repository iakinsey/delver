package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentColdPreparationResumesCommittedPages(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	rules, destinations := policy.Configuration(), policy.RecoveryPolicy()
	policy.Close()
	raw, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	rulesPath := filepath.Join(root, "rules.json")
	if err = os.WriteFile(rulesPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var rows []lab.Pending
	var data []byte
	for i := 1; i <= 65; i++ {
		row, err := lab.CandidatePending(lab.CandidateRecord{ID: int64(i), Candidate: frontier.Candidate{Sequence: int64(i), State: "pending", Request: message.FetcherRequest{URI: fmt.Sprintf("https://fixture.test/%d", i), Host: "fixture.test"}}})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
		raw, err = json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, raw...), '\n')
	}
	sum := sha256.Sum256(data)
	source := hex.EncodeToString(sum[:])
	input := filepath.Join(root, "records.jsonl")
	if err = os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "prepared")
	if err = os.Mkdir(output, 0700); err != nil {
		t.Fatal(err)
	}
	if err = protection.CreateReplayPolicy(filepath.Join(output, "policy.sqlite"), rules, destinations); err != nil {
		t.Fatal(err)
	}
	p, err := protection.Open(filepath.Join(output, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := lab.NewManifest("pebble", source, 1, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	database, err := lab.Create(filepath.Join(output, "cold"), manifest)
	if err != nil {
		t.Fatal(err)
	}
	err = database.WithOwner(manifest.Owners[0], func(engine lab.Engine) error {
		return lab.ImportResidentRecords(ctx, engine, source+"/0/0", rows[:63], p)
	})
	if err != nil {
		t.Fatal(err)
	}
	database.Close()
	p.Close()
	if err = prepareCold(input, output, rulesPath, strings.Repeat("a", 64), 1, destinations, true); err == nil {
		t.Fatal("changed source allowed")
	}
	if err = prepareCold(input, output, rulesPath, source, 1, destinations, true); err != nil {
		t.Fatal(err)
	}
	database, err = lab.Open(filepath.Join(output, "cold"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	err = database.WithReadView(ctx, manifest.Owners[0], func(reader lab.Reader) error {
		records, e := reader.Scan(ctx, []byte("resident/record/"), nil, 128)
		if e != nil {
			return e
		}
		if len(records) != 65 {
			return fmt.Errorf("records=%d", len(records))
		}
		receipts, e := reader.Scan(ctx, []byte("resident/import/"), nil, 128)
		if e != nil {
			return e
		}
		if len(receipts) != 2 {
			return fmt.Errorf("receipts=%d", len(receipts))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(output, "complete.json")); err != nil {
		t.Fatal(err)
	}
}
