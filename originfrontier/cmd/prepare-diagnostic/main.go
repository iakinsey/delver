// prepare-diagnostic emits a private clone registry. It never contacts a server
// and never mutates its input registry or production storage.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/iakinsey/delver/application"
)

func run() error {
	source := flag.String("registry", "", "private copied registry")
	root := flag.String("experiment-root", "", "target isolated root")
	cid := flag.String("crawl", "", "captured crawl ID")
	rid := flag.String("run", "", "captured run ID")
	residentDelivery := flag.Bool("resident-delivery", false, "diagnose resident request delivery ownership with durable enqueue/completion")
	direct := flag.Bool("direct-frontier", false, "frontier directly implements fetch input queue; volatile diagnostic")
	journalQueues := flag.Bool("journal-queues", false, "diagnose shared synchronous pipeline delivery journal")
	sequentialQueues := flag.Bool("sequential-queues", false, "diagnose sequential durable pipeline log with RAM index")
	flag.Parse()
	if !strings.HasPrefix(filepath.Clean(*root), "/var/lib/delver-experiments/") || *cid == "" || *rid == "" {
		return errors.New("isolated root, crawl and run required")
	}
	data, err := os.ReadFile(*source)
	if err != nil {
		return err
	}
	var registry map[string]json.RawMessage
	if err = json.Unmarshal(data, &registry); err != nil {
		return err
	}
	var crawls map[string]application.CrawlRecord
	if err = json.Unmarshal(registry["crawls"], &crawls); err != nil {
		return err
	}
	record, ok := crawls[*cid]
	if !ok {
		return errors.New("capture crawl absent")
	}
	var selected *application.CrawlRun
	for i := range record.Runs {
		if record.Runs[i].ID == *rid {
			selected = &record.Runs[i]
			break
		}
	}
	if selected == nil {
		return errors.New("capture run absent")
	}
	if record.Expert != nil || selected.Expert != nil {
		return errors.New("diagnostic conversion requires captured guided pipeline")
	}
	// This incomplete ceiling is stopped by its external timed controller. The
	// production drain detector recognizes only the legacy frontier's job types;
	// do not disguise the new publisher as one or claim termination coverage.
	selected.Definition.Termination.WhenDrained = false
	record.Definition.Termination.WhenDrained = false
	runRoot := filepath.Join(*root, "workspace", "crawls", *cid, "runs", *rid)
	pipeline, err := application.CompileCrawl(runRoot, *rid, selected.Definition)
	if err != nil {
		return err
	}
	strategy := "host_diverse"
	for _, w := range pipeline.Workers {
		if w.Type == "frontier_publisher" {
			var p struct {
				Strategy string `json:"strategy"`
			}
			_ = json.Unmarshal(w.Parameters, &p)
			if p.Strategy != "" {
				strategy = p.Strategy
			}
		}
	}
	resources := pipeline.Resources[:0]
	for i := range pipeline.Resources {
		r := &pipeline.Resources[i]
		if *direct && r.Type == "frontier_store" {
			continue
		}
		if *direct && r.Type == "crawl_queue" {
			var p struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(r.Parameters, &p); err != nil {
				return err
			}
			r.Type = "frontier_next_ready"
			r.Parameters, _ = json.Marshal(map[string]interface{}{"path": p.Path, "strategy": strategy, "max_pending": 100000})
		}
		if r.Type == "crawl_queue" && *residentDelivery {
			r.Type = "frontier_next_requests"
		}
		if r.Type == "file_queue" && (*journalQueues || *sequentialQueues) {
			var p struct {
				Name        string `json:"name"`
				MaxSize     int    `json:"max_size"`
				MaxAttempts int    `json:"max_attempts"`
			}
			if err := json.Unmarshal(r.Parameters, &p); err != nil {
				return err
			}
			engine, file := "sqlite", "pipeline.sqlite"
			if *sequentialQueues {
				engine, file = "sequential", "pipeline.log"
			}
			r.Type = "frontier_next_delivery"
			r.Parameters, _ = json.Marshal(map[string]interface{}{"path": filepath.Join(runRoot, file), "engine": engine, "name": p.Name, "max_size": p.MaxSize, "max_attempts": p.MaxAttempts})
		}
		if r.Type == "frontier_store" {
			r.Type = "frontier_next"
			r.Parameters = json.RawMessage(`{"max_pending":100000}`)
		}
		resources = append(resources, *r)
	}
	pipeline.Resources = resources
	workers := pipeline.Workers[:0]
	for _, w := range pipeline.Workers {
		if w.Type == "frontier_cleanup" || *direct && w.Type == "frontier_publisher" {
			continue
		} // No false maintenance-completion measurements.
		if w.Type == "frontier_admission" || w.Type == "frontier_publisher" || w.Type == "frontier_accumulator" {
			var parameters map[string]json.RawMessage
			if err := json.Unmarshal(w.Parameters, &parameters); err != nil {
				return err
			}
			parameters["frontier"] = parameters["frontier_store"]
			if *direct {
				parameters["frontier"] = json.RawMessage(`"requests"`)
			}
			delete(parameters, "frontier_store")
			w.Parameters, err = json.Marshal(parameters)
			if err != nil {
				return err
			}
			switch w.Type {
			case "frontier_admission":
				w.Type = "frontier_next_admission"
			case "frontier_publisher":
				w.Type = "frontier_next_publisher"
			default:
				w.Type = "frontier_next_discovery"
			}
		}
		workers = append(workers, w)
	}
	pipeline.Workers = workers
	record.Expert = &pipeline
	selected.Expert = &pipeline
	selected.Desired, selected.State = "paused", "paused"
	selected.ConfigurationSnapshot, err = json.Marshal(map[string]interface{}{"definition": selected.Definition, "pipeline": pipeline})
	if err != nil {
		return err
	}
	record.Runs = []application.CrawlRun{*selected}
	record.Operations = nil
	registry["crawls"], err = json.Marshal(map[string]application.CrawlRecord{*cid: record})
	if err != nil {
		return err
	}
	output, err := json.Marshal(registry)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(output)
	return err
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
