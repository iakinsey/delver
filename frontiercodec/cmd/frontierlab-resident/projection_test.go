package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentProjectionDoesNotWidenRootURLBlock(t *testing.T) {
	root := t.TempDir()
	input := filepath.Join(root, "input.jsonl")
	file, err := os.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	for i, uri := range []string{"https://fixture.test/", "https://fixture.test/allowed"} {
		c := frontier.Candidate{Sequence: int64(i + 1), State: "pending", Request: message.FetcherRequest{URI: uri, Host: "fixture.test"}}
		row, err := lab.CandidatePending(lab.CandidateRecord{ID: int64(i + 1), Candidate: c})
		if err != nil {
			t.Fatal(err)
		}
		if err = encoder.Encode(map[string]interface{}{"id": row.ID, "site": row.Site, "http_origin": row.Origin, "ordering": row.Orders, "candidate": c}); err != nil {
			t.Fatal(err)
		}
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	policy := protection.RecoveryPolicy{Format: 1, Entries: []protection.Entry{{Value: "https://fixture.test/"}}}
	for _, kind := range []string{"active", "records"} {
		output := filepath.Join(root, kind+".jsonl")
		if kind == "active" {
			err = project(input, output, policy)
		} else {
			err = projectRecords(input, output, policy)
		}
		if err != nil {
			t.Fatal(err)
		}
		file, err = os.Open(output)
		if err != nil {
			t.Fatal(err)
		}
		scan := bufio.NewScanner(file)
		count := 0
		for scan.Scan() {
			count++
			var uri string
			if kind == "active" {
				var c lab.ResidentChange
				if err = json.Unmarshal(scan.Bytes(), &c); err != nil {
					t.Fatal(err)
				}
				uri = c.Row.URI
			} else {
				var row lab.Pending
				if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
				uri = row.URI
			}
			if uri != "https://fixture.test/allowed" {
				t.Fatal("wrong URL scope", uri)
			}
		}
		if err = scan.Err(); err != nil {
			t.Fatal(err)
		}
		file.Close()
		if count != 1 {
			t.Fatal("allowed page disappeared", kind, count)
		}
	}
}
