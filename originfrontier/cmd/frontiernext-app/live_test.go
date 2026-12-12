package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveRegistryRejectsMissingOrWeakenedNetworkRestrictions(t *testing.T) {
	good := `{"crawls":{"fixture":{"expert":{"config":{"retain_text_content":false,"http_client":{"socks5_url":"socks5h://127.0.0.1:5567","require_proxy":true,"allowed_host_suffixes":["onion"]}}}}}}`
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"captured", good, true},
		{"unfinished spine", strings.Replace(good, `"retain_text_content":false`, `"store_engine":"resident_spine_fixture","retain_text_content":false`, 1), false},
		{"unfinished accounting spine", strings.Replace(good, `"retain_text_content":false`, `"store_engine":"resident_spine_accounting_fixture","retain_text_content":false`, 1), false},
		{"empty", `{}`, false},
		{"optional proxy", strings.Replace(good, `"require_proxy":true`, `"require_proxy":false`, 1), false},
		{"other proxy", strings.Replace(good, "127.0.0.1:5567", "127.0.0.1:9050", 1), false},
		{"no hostname restriction", strings.Replace(good, `["onion"]`, `[]`, 1), false},
		{"broader restriction", strings.Replace(good, `["onion"]`, `["onion","example.com"]`, 1), false},
		{"retained text", strings.Replace(good, `"retain_text_content":false`, `"retain_text_content":true`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "workspace"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "workspace", "crawls.json"), []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			err := checkLiveRegistry(root)
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
		})
	}
}

func TestLiveNativeRegistryRequiresIntegratedMaintenance(t *testing.T) {
	const pipeline = `{"config":{"retain_text_content":false,"http_client":{"socks5_url":"socks5h://127.0.0.1:5567","require_proxy":true,"allowed_host_suffixes":["onion"]}},"resources":[{"name":"requests","type":"frontier_next_ready","parameters":{"store_engine":"resident_spine_accounting_fixture","source_routing":false}}],"workers":[{"type":"frontier_next_projection","manager":"job","count":1,"interval":1000000000,"parameters":{"frontier":"requests"}}]}`
	for _, tc := range []struct {
		name, from, to string
		valid          bool
	}{
		{"integrated", "", "", true},
		{"missing worker", `"frontier_next_projection"`, `"other_worker"`, false},
		{"unbound worker", `"frontier":"requests"`, `"frontier":"other"`, false},
		{"parallel workers", `"count":1`, `"count":2`, false},
		{"no polling recovery", `"interval":1000000000`, `"interval":0`, false},
		{"unsupported routing", `"source_routing":false`, `"source_routing":true`, false},
		{"legacy accounting", `"resident_spine_accounting_fixture"`, `"resident_spine_fixture"`, false},
		{"unsupported purge depth", `"require_proxy":true`, `"require_proxy":true,"restricted_purge_depth":1`, false},
		{"retained text", `"retain_text_content":false`, `"retain_text_content":true`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := pipeline
			if tc.from != "" {
				raw = strings.Replace(raw, tc.from, tc.to, 1)
			}
			var p interface{}
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(map[string]interface{}{"crawls": map[string]interface{}{"fixture": map[string]interface{}{"expert": p}}})
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "workspace"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "workspace", "crawls.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			err = checkLiveRegistry(root)
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
		})
	}
}
