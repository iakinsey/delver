package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/types/message"
)

func runArgs(t *testing.T, args ...string) error {
	t.Helper()
	savedFlags, savedArgs := flag.CommandLine, os.Args
	defer func() { flag.CommandLine, os.Args = savedFlags, savedArgs }()
	flag.CommandLine = flag.NewFlagSet("fixture", flag.ContinueOnError)
	os.Args = append([]string{"fixture"}, args...)
	return run()
}

func TestResumePreparationVerifiesExistingRowsBeforeSkipping(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "resume", true: "changed"}[changed], func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "input.jsonl")
			proof := filepath.Join(dir, "proof.json")
			output := filepath.Join(dir, "output")
			source, policy := strings.Repeat("a", 64), strings.Repeat("b", 64)
			var lines []byte
			var rows []lab.Pending
			for i, uri := range []string{"https://first.example.test/", "https://second.other.test/"} {
				c := frontier.Candidate{State: "pending", Sequence: int64(i + 1), Request: message.FetcherRequest{URI: uri, Depth: i}}
				record := frontier.ReplayPrimaryRecord{ID: uint64(i + 1), Site: map[int]string{0: "example.test", 1: "other.test"}[i], HTTPOrigin: strings.TrimSuffix(uri, "/"), Ordering: map[string][]byte{"b": {byte(i + 1)}, "d": {byte(3 - i)}, "h": {byte(i + 1)}}, Candidate: c}
				raw, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				row, err := lab.ProjectPrimary(raw)
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, row)
				lines = append(append(lines, raw...), '\n')
			}
			if err := os.WriteFile(input, lines, 0600); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(lines)
			raw, _ := json.Marshal(map[string]interface{}{"verified": true, "input_sha256": hex.EncodeToString(digest[:]), "capture_sha256": source, "policy_digest": policy, "maximum_id": uint64(2)})
			if err := os.WriteFile(proof, raw, 0600); err != nil {
				t.Fatal(err)
			}
			m, err := lab.NewManifest("pebble", source, 2, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			if err = m.SetImportedIDCeiling(2); err != nil {
				t.Fatal(err)
			}
			store, err := lab.Create(output, m)
			if err != nil {
				t.Fatal(err)
			}
			first := rows[0]
			if changed {
				first.Payload = []byte(`{"state":"completed"}`)
			}
			owner, err := m.RouteCanonicalSite(first.Site)
			if err != nil {
				t.Fatal(err)
			}
			err = store.WithOwner(owner, func(e lab.Engine) error {
				return (lab.HotCold{Engine: e}).Apply(context.Background(), []lab.Pending{first})
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			err = runArgs(t, "-mode", "resume-prepare", "-input", input, "-proof", proof, "-policy-digest", policy, "-output", output, "-engine", "pebble", "-shards", "2", "-budget-mib", "16")
			if changed {
				if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
					t.Fatal("changed fixture accepted", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			store, err = lab.Open(output)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for _, row := range rows {
				owner, _ := m.RouteCanonicalSite(row.Site)
				if err = store.WithOwner(owner, func(e lab.Engine) error { _, err := lab.LoadPending(context.Background(), e, row.ID); return err }); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
