package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentLifecycleScreenUsesRealQueueAndDrainsAllDeliveries(t *testing.T) {
	testResidentLifecycle(t, false, false)
}
func TestResidentAppendLifecycleUsesRealQueueAndDrainsAllDeliveries(t *testing.T) {
	testResidentLifecycle(t, true, false)
}
func TestResidentRequestOwnerLifecycleUsesRealQueueAndDrainsAllDeliveries(t *testing.T) {
	testResidentLifecycle(t, false, true)
}
func testResidentLifecycle(t *testing.T, appendJournal, requests bool) {
	root := t.TempDir()
	working := filepath.Join(root, "working")
	if err := os.Mkdir(working, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := protection.Open(filepath.Join(working, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := lab.NewManifest("pebble", strings.Repeat("a", 64), 2, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	db, err := lab.Create(filepath.Join(working, "cold"), m)
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(root, "active.jsonl")
	f, err := os.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for i := int64(1); i <= 8; i++ {
		uri := "https://first.test/" + string(rune('a'+i))
		if i%2 == 0 {
			uri = "https://second.test/" + string(rune('a'+i))
		}
		row, e := lab.CandidatePending(lab.CandidateRecord{ID: i, Candidate: frontiermodel.Candidate{State: "pending", Sequence: i, Request: message.FetcherRequest{URI: uri}}})
		if e != nil {
			t.Fatal(e)
		}
		owner, e := m.RouteCanonicalSite(row.Site)
		if e != nil {
			t.Fatal(e)
		}
		if e = db.WithOwner(owner, func(engine lab.Engine) error {
			return lab.ImportResidentRecords(context.Background(), engine, uri, []lab.Pending{row}, p)
		}); e != nil {
			t.Fatal(e)
		}
		row.Payload = nil
		if e = enc.Encode(lab.ResidentChange{Row: row, State: "pending"}); e != nil {
			t.Fatal(e)
		}
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	policyDigest := p.RecoveryPolicy().Digest
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(working, "complete.json"), []byte(`{"complete":true,"records":8}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = lifecycleScreen(input, filepath.Join(root, "measurement"), working, 5, appendJournal, policyDigest, lifecycleOptions{Requests: requests, ResidentBudget: 32 << 20}); err != nil {
		t.Fatal(err)
	}
}
