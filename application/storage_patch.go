package application

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"io"
)

// Decode only to json.Number so unrelated custom integers remain exact.
func patchStorage(raw json.RawMessage) (interface{}, error) {
	var req struct {
		RetainTextContent *bool                           `json:"retain_text_content"`
		ConfigurationJSON string                          `json:"configuration_json"`
		Reclamation       map[string]frontier.Reclamation `json:"reclamation"`
		History           map[string]history.Options      `json:"history"`
	}
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	decoder := json.NewDecoder(bytes.NewBufferString(req.ConfigurationJSON))
	decoder.UseNumber()
	var document map[string]interface{}
	if e := decoder.Decode(&document); e != nil {
		return nil, e
	}
	var tail interface{}
	if e := decoder.Decode(&tail); e != io.EOF || document == nil {
		return nil, fmt.Errorf("pipeline must be one JSON object")
	}
	if req.RetainTextContent != nil {
		c, _ := document["config"].(map[string]interface{})
		if c == nil {
			c = map[string]interface{}{}
		}
		c["retain_text_content"] = *req.RetainTextContent
		document["config"] = c
	}
	foundR, foundH := map[string]bool{}, map[string]bool{}
	resources, _ := document["resources"].([]interface{})
	workers, _ := document["workers"].([]interface{})
	// Recovery sinks and the live native processor can own the same history
	// file. Compression is a property of that file, not an independent writer.
	historyByPath := map[string]history.Options{}
	for _, entry := range workers {
		r, ok := entry.(map[string]interface{})
		if !ok || r["type"] != "jsonl_sink" && r["type"] != "frontier_next_processor" {
			continue
		}
		name, _ := r["name"].(string)
		value, requested := req.History[name]
		if !requested {
			continue
		}
		if err := value.Resolve(); err != nil {
			return nil, err
		}
		params, _ := r["parameters"].(map[string]interface{})
		path, _ := params["path"].(string)
		if path != "" {
			if previous, found := historyByPath[path]; found && (previous.Enabled != value.Enabled || previous.SegmentBytes != value.SegmentBytes) {
				return nil, fmt.Errorf("conflicting history settings for shared path")
			}
			historyByPath[path] = value
		}
	}
	for _, entry := range append(resources, workers...) {
		r, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := r["name"].(string)
		params, _ := r["parameters"].(map[string]interface{})
		if params == nil {
			params = map[string]interface{}{}
		}
		if value, ok := req.Reclamation[name]; ok && (r["type"] == "frontier_store" || r["type"] == "origin_backlog") {
			if e := value.Resolve(); e != nil {
				return nil, e
			}
			params["reclamation"] = value
			r["parameters"] = params
			foundR[name] = true
		}
		value, updateHistory := req.History[name]
		if path, _ := params["path"].(string); path != "" {
			if shared, ok := historyByPath[path]; ok {
				value, updateHistory = shared, true
			}
		}
		if updateHistory && (r["type"] == "jsonl_sink" || r["type"] == "frontier_next_processor") {
			if e := value.Resolve(); e != nil {
				return nil, e
			}
			params["history"] = value
			r["parameters"] = params
			foundH[name] = true
		}
	}
	for name := range req.Reclamation {
		if !foundR[name] {
			return nil, fmt.Errorf("frontier store %q not found", name)
		}
	}
	for name := range req.History {
		if !foundH[name] {
			return nil, fmt.Errorf("JSONL sink %q not found", name)
		}
	}
	updated, e := json.MarshalIndent(document, "", "  ")
	if e != nil {
		return nil, e
	}
	if _, e = Decode(bytes.NewReader(updated)); e != nil {
		return nil, e
	}
	return map[string]interface{}{"configuration_json": string(updated)}, nil
}
