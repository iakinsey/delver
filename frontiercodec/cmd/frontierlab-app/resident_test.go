package main

import (
	"bytes"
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

func TestResidentBaselineLocalitySortPreservesTraversalAndRejectsDuplicateIDs(t *testing.T) {
	root, path, database, m, policy := baselineFixture(t)
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join(root, "rows.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var first lab.ResidentChange
	if err = json.Unmarshal(raw, &first); err != nil {
		t.Fatal(err)
	}
	changes := []lab.ResidentChange{first}
	var imported []lab.Pending
	for id := int64(2); id <= 3; id++ {
		row, err := lab.CandidatePending(lab.CandidateRecord{ID: id, Candidate: frontier.Candidate{Sequence: id - 1, State: "pending", Request: message.FetcherRequest{URI: fmt.Sprintf("https://fixture.test/page%d", id), Depth: int(id)}}})
		if err != nil {
			t.Fatal(err)
		}
		imported = append(imported, row)
		row.Payload = nil
		changes = append(changes, lab.ResidentChange{Row: row, State: "pending"})
	}
	if err = database.WithOwner(m.Owners[0], func(e lab.Engine) error { return lab.ImportResidentRecords(ctx, e, "extra", imported, policy) }); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var proof residentBaseline
	if err = json.Unmarshal(raw, &proof); err != nil {
		t.Fatal(err)
	}
	write := func(rows []lab.ResidentChange) {
		t.Helper()
		var buf bytes.Buffer
		for _, row := range rows {
			if err := json.NewEncoder(&buf).Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		sum := sha256.Sum256(buf.Bytes())
		proof.RowsSHA = hex.EncodeToString(sum[:])
		proof.Records = len(rows)
		if err := os.WriteFile(filepath.Join(root, "rows.jsonl"), buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write([]lab.ResidentChange{changes[2], changes[0], changes[1]})
	got, _, err := loadResidentBaseline(ctx, root, path, database, m, policy)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range got {
		if row.Row.ID != int64(i+1) {
			t.Fatal("bootstrap reads are not ordered by stable ID")
		}
		candidate, err := lab.ValidateResidentRecord(row.Row)
		if err != nil {
			t.Fatal(err)
		}
		want := int64(i)
		if i == 0 {
			want = 7
		}
		if candidate.Sequence != want {
			t.Fatal("locality sort changed traversal sequence", candidate.Sequence, want)
		}
	}
	write([]lab.ResidentChange{changes[2], changes[0], changes[1], changes[0]})
	if _, _, err = loadResidentBaseline(ctx, root, path, database, m, policy); err == nil {
		t.Fatal("duplicate active identity accepted")
	}
}

func baselineFixture(t *testing.T) (string, string, *lab.Lab, lab.Manifest, *protection.Policy) {
	t.Helper()
	root := t.TempDir()
	ctx := context.Background()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { policy.Close() })
	m, err := lab.NewManifest("pebble", strings.Repeat("a", 64), 1, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	database, err := lab.Create(filepath.Join(root, "cold"), m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	row, err := lab.CandidatePending(lab.CandidateRecord{ID: 1, Candidate: frontier.Candidate{Sequence: 7, State: "pending", Request: message.FetcherRequest{URI: "https://fixture.test/page", Host: "fixture.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	err = database.WithOwner(m.Owners[0], func(engine lab.Engine) error {
		return lab.ImportResidentRecords(ctx, engine, "fixture", []lab.Pending{row}, policy)
	})
	if err != nil {
		t.Fatal(err)
	}
	row.Payload = nil
	raw, err := json.Marshal(lab.ResidentChange{Row: row, State: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err = os.WriteFile(filepath.Join(root, "rows.jsonl"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	proof := residentBaseline{CompleteActiveSet: true, EmptyRequestQueues: true, Version: 1, SourceSHA: m.SourceSHA256, RowsSHA: hex.EncodeToString(sum[:]), Policy: policy.RecoveryPolicy().Digest, RowsFile: "rows.jsonl", Records: 1, MaxSequence: 9007199254740997}
	raw, err = json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "baseline.json")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return root, path, database, m, policy
}
func TestResidentBaselineHydratesOnlyVerifiedCapturedMetadata(t *testing.T) {
	root, path, database, m, policy := baselineFixture(t)
	initial, seed, err := loadResidentBaseline(context.Background(), root, path, database, m, policy)
	if err != nil || len(initial) != 1 || seed != 9007199254740997 {
		t.Fatal(len(initial), seed, err)
	}
	if _, err = lab.ValidateResidentRecord(initial[0].Row); err != nil {
		t.Fatal(err)
	}
}
func TestResidentBaselineRejectsChangedProofOrOpaqueData(t *testing.T) {
	for _, kind := range []string{"policy", "hash", "count", "traversal", "opaque", "escape"} {
		t.Run(kind, func(t *testing.T) {
			root, path, database, m, policy := baselineFixture(t)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var proof residentBaseline
			if err = json.Unmarshal(raw, &proof); err != nil {
				t.Fatal(err)
			}
			rowsPath := filepath.Join(root, "rows.jsonl")
			switch kind {
			case "policy":
				proof.Policy = strings.Repeat("b", 64)
			case "hash":
				proof.RowsSHA = strings.Repeat("c", 64)
			case "count":
				proof.Records++
			case "escape":
				proof.RowsFile = filepath.Join(t.TempDir(), "outside.jsonl")
			case "traversal", "opaque":
				raw, err = os.ReadFile(rowsPath)
				if err != nil {
					t.Fatal(err)
				}
				var change lab.ResidentChange
				if err = json.Unmarshal(raw, &change); err != nil {
					t.Fatal(err)
				}
				if kind == "traversal" {
					change.Row.Orders["b"] = []byte("changed")
				} else {
					change.Row.Payload = json.RawMessage(`{"unexpected":"body"}`)
				}
				raw, err = json.Marshal(change)
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, '\n')
				if err = os.WriteFile(rowsPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(raw)
				proof.RowsSHA = hex.EncodeToString(sum[:])
			}
			raw, err = json.Marshal(proof)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err = loadResidentBaseline(context.Background(), root, path, database, m, policy); err == nil {
				t.Fatal("invalid baseline accepted", kind)
			}
		})
	}
}
