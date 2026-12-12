package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// The experimental live entry remains bound to one permitted local proxy.
// The launcher additionally denies all non-loopback IP traffic in systemd.
// This does not authorize production paths or disable protection capability checks.
func checkLiveRegistry(root string) error {
	raw, err := os.ReadFile(filepath.Join(root, "workspace", "crawls.json"))
	if err != nil {
		return err
	}
	var registry map[string]interface{}
	if err = json.Unmarshal(raw, &registry); err != nil {
		return err
	}
	checked := 0
	var walk func(interface{}, bool) error
	walk = func(value interface{}, nativeMaintenance bool) error {
		switch v := value.(type) {
		case map[string]interface{}:
			if _, pipeline := v["resources"].([]interface{}); pipeline {
				nativeMaintenance = hasNativeMaintenance(v)
			}
			if engine, _ := v["store_engine"].(string); engine == "resident_spine_fixture" || engine == "resident_spine_accounting_fixture" {
				if engine != "resident_spine_accounting_fixture" || !nativeMaintenance {
					return errors.New("live native frontier requires its bound maintenance worker")
				}
				if routing, _ := v["source_routing"].(bool); routing {
					return errors.New("live native experiment requires direct analysis publication")
				}
			}
			if client, ok := v["http_client"].(map[string]interface{}); ok {
				proxy, _ := client["socks5_url"].(string)
				required, _ := client["require_proxy"].(bool)
				suffixes, _ := client["allowed_host_suffixes"].([]interface{})
				if proxy != "socks5h://127.0.0.1:5567" || !required || len(suffixes) != 1 || suffixes[0] != "onion" {
					return errors.New("live experiment requires the captured onion-only required proxy policy")
				}
				if retain, _ := v["retain_text_content"].(bool); retain {
					return errors.New("live experiment text retention must be disabled")
				}
				if depth, _ := client["restricted_purge_depth"].(float64); nativeMaintenance && depth != 0 {
					return errors.New("live native experiment requires supported purge-depth configuration")
				}
				checked++
			}
			for _, child := range v {
				if err := walk(child, nativeMaintenance); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, child := range v {
				if err := walk(child, nativeMaintenance); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err = walk(registry, false); err != nil {
		return err
	}
	if checked == 0 {
		return errors.New("live experiment has no checked network configuration")
	}
	return nil
}

// The direct native path is eligible for an isolated live experiment only
// with the same single maintenance job exercised by the controlled runs.
func hasNativeMaintenance(pipeline map[string]interface{}) bool {
	resources, _ := pipeline["resources"].([]interface{})
	frontier := ""
	for _, raw := range resources {
		resource, _ := raw.(map[string]interface{})
		parameters, _ := resource["parameters"].(map[string]interface{})
		if parameters["store_engine"] == "resident_spine_accounting_fixture" {
			if frontier != "" || resource["type"] != "frontier_next_ready" {
				return false
			}
			frontier, _ = resource["name"].(string)
		}
	}
	if frontier == "" {
		return false
	}
	workers, _ := pipeline["workers"].([]interface{})
	matched := 0
	for _, raw := range workers {
		w, _ := raw.(map[string]interface{})
		if w["type"] != "frontier_next_projection" {
			continue
		}
		parameters, _ := w["parameters"].(map[string]interface{})
		interval, _ := w["interval"].(float64)
		if w["manager"] != "job" || w["count"] != float64(1) || parameters["frontier"] != frontier || interval <= 0 || interval > float64(1e9) {
			return false
		}
		matched++
	}
	return matched == 1
}
