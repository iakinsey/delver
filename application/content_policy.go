package application

import (
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/extractors"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"sort"
)

const ContentMetadataOnly = "content_metadata_only"
const ContentRequiresPlaintext = "content_requires_plaintext"

var workerContent = map[string]bool{}
var resourceContent = map[string]bool{}
var workerNeedsText = map[string]bool{}
var resourceNeedsText = map[string]bool{}

func requiresContentText(values []ProtectionCapability) bool {
	for _, v := range values {
		if text, ok := v.(string); ok && text == ContentRequiresPlaintext {
			return true
		}
	}
	return false
}

func declaredContent(values []ProtectionCapability) bool {
	for _, v := range values {
		if s, ok := v.(string); ok && s == ContentMetadataOnly {
			return true
		}
	}
	return false
}

// Resolve via the existing registry and pipeline preparation; unknown writers
// are rejected rather than assumed safe because their names look familiar.
func prepareContentPolicy(a config.Application) (config.Application, error) {
	registryMutex.RLock()
	defer registryMutex.RUnlock()
	return prepareContentPolicyLocked(a)
}
func prepareContentPolicyLocked(a config.Application) (config.Application, error) {
	fields := map[string]bool{}
	for _, r := range a.Resources {
		if !a.Config.RetainTextContent && resourceFactories[r.Type] != nil && (!resourceContent[r.Type] || resourceNeedsText[r.Type]) {
			return a, fmt.Errorf("resource %s requires content_metadata_only retention support", r.Type)
		}
		switch r.Type {
		case "frontier_store":
			var p frontier.StoreParams
			if e := json.Unmarshal(r.Parameters, &p); e != nil {
				return a, e
			}
			if p.RepeatedPages != nil {
				if a.Config.RepeatedPages == nil {
					v := *p.RepeatedPages
					a.Config.RepeatedPages = &v
				} else if !a.Config.RetainTextContent && (a.Config.RepeatedPages.MaxTextKiB != p.RepeatedPages.MaxTextKiB || a.Config.RepeatedPages.MaxDestinations != p.RepeatedPages.MaxDestinations) {
					return a, fmt.Errorf("no-text pipeline requires compatible repeated-page profile bounds")
				}
			}
		case "channel_queue", "crawl_queue", "file_queue", "filesystem_object_store", "persistent_map", "multi_host_map", "timer", "bloom_filter", "rolling_bloom_filter":
		default:
			if !a.Config.RetainTextContent && (!resourceContent[r.Type] || resourceNeedsText[r.Type]) {
				return a, fmt.Errorf("resource %s must declare content_metadata_only or retain_text_content must be enabled", r.Type)
			}
		}
	}
	for _, w := range a.Workers {
		if !a.Config.RetainTextContent && workerFactories[w.Type] != nil && (!workerContent[w.Type] || workerNeedsText[w.Type]) {
			return a, fmt.Errorf("worker %s requires content_metadata_only retention support", w.Type)
		}
		switch w.Type {
		case "composite_extractor":
			var p struct {
				Enabled []string `json:"enabled"`
			}
			if e := json.Unmarshal(w.Parameters, &p); e != nil {
				return a, e
			}
			for _, name := range p.Enabled {
				switch name {
				case "url", "text", "title", "adversarial", "company_name", "country", "language", "sentiment", "ngram":
				default:
					r, ok := extractors.Registered(name)
					if !a.Config.RetainTextContent && (!ok || !r.MetadataOnly && !r.BodyOutput) {
						return a, fmt.Errorf("extractor %s must declare metadata-only or body-output retention support", name)
					}
					if r.BodyOutput {
						var instance extractors.Extractor
						if r.Factory != nil {
							instance = r.Factory()
						}
						if instance == nil || instance.Name() != name {
							return a, fmt.Errorf("body-output extractor name must match registration %s", name)
						}
						fields[name] = true
					}
				}
			}
		case "http_fetcher", "fixed_seed_publisher", "rss_feed_publisher", "frontier_admission", "frontier_accumulator", "frontier_publisher", "frontier_cleanup", "jsonl_sink", "transformer", "dfs_basic_accumulator", "news_accumulator", "dfs_basic_publisher":
		default:
			if !a.Config.RetainTextContent && (!workerContent[w.Type] || workerNeedsText[w.Type]) {
				return a, fmt.Errorf("worker %s must declare content_metadata_only or retain_text_content must be enabled", w.Type)
			}
		}
	}
	a.Config.ContentBodyFields = nil
	for k := range fields {
		a.Config.ContentBodyFields = append(a.Config.ContentBodyFields, k)
	}
	sort.Strings(a.Config.ContentBodyFields)
	if e := content.ValidateBodyOutputs(a.Config.ContentBodyFields); e != nil {
		return a, e
	}
	if a.Config.RepeatedPages != nil {
		if e := a.Config.RepeatedPages.Validate(); e != nil {
			return a, e
		}
	}
	return a, nil
}
func contentSettings(a config.Application) repetition.Settings {
	if a.Config.RepeatedPages != nil {
		return *a.Config.RepeatedPages
	}
	return repetition.Default()
}
