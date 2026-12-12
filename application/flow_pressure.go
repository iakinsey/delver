package application

import (
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// Follow the ordinary worker/queue routes so custom processing workers receive
// the same downstream pressure accounting as built-ins. Fetch input is a
// separate admission domain and must not block itself through this gate.
func downstreamPressureQueues(workers []config.Worker) map[string]bool {
	queues, fetchInputs := map[string]bool{}, map[string]bool{}
	for _, w := range workers {
		if w.Type == "http_fetcher" {
			fetchInputs[w.Inbox] = true
			if w.Outbox != "" {
				queues[w.Outbox] = true
			}
		}
		if w.Type == "composite_extractor" || w.Type == "frontier_accumulator" || w.Type == "jsonl_sink" || w.Type == "transformer" {
			if w.Inbox != "" {
				queues[w.Inbox] = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, w := range workers {
			if queues[w.Inbox] && w.Outbox != "" && !fetchInputs[w.Outbox] && !queues[w.Outbox] {
				queues[w.Outbox] = true
				changed = true
			}
		}
	}
	for name := range fetchInputs {
		delete(queues, name)
	}
	return queues
}

func (p *preparedApplication) pressure() flow.Pressure {
	pressure := flow.Pressure{Queues: map[string]int64{}, OldestSeconds: map[string]float64{}, MemoryMB: flow.PressureMemoryMB()}
	inspection := p.app.Config.HTTPClient.Protection.MemorySnapshot()
	pressure.InspectionReservedBytes = inspection.ReservedBytes
	pressure.InspectionPeakBytes = inspection.PeakBytes
	pressure.InspectionActive = inspection.Active
	pressure.InspectionWaiters = inspection.Waiters
	pressure.ResourceMetrics = map[string]map[string]int64{}
	if p.reporting != nil {
		pressure.ResourceMetrics["report"] = p.reporting.Performance()
	}
	for name, resource := range p.resources {
		if source, ok := resource.(interface{ Performance() map[string]int64 }); ok {
			pressure.ResourceMetrics[name] = source.Performance()
		}
	}
	for name := range downstreamPressureQueues(p.workerDefinitions()) {
		resource := p.resources[name]
		if q, ok := resource.(interface {
			Pressure() (map[string]int64, float64, error)
		}); ok {
			counts, age, e := q.Pressure()
			if e != nil {
				pressure.Health = "queue unavailable: " + name
			} else {
				pressure.Queues[name] = counts["pending"] + counts["leased"]
				pressure.OldestSeconds[name] = age
			}
			continue
		}
		if q, ok := resource.(interface {
			Counts() (map[string]int64, error)
		}); ok {
			counts, e := q.Counts()
			if e != nil {
				pressure.Health = "queue unavailable: " + name
			} else {
				pressure.Queues[name] = counts["pending"] + counts["leased"]
			}
		}
	}
	// Snapshot storage paths before the controller starts. Copying the whole
	// application here races with HTTP client wiring during startup.
	for _, path := range p.pressurePaths {
		free, err := diskFreeMB(path)
		if err != nil {
			pressure.Health = "disk capacity unavailable"
			continue
		}
		if !pressure.DiskKnown || free < pressure.DiskFreeMB {
			pressure.DiskFreeMB = free
		}
		pressure.DiskKnown = true
	}

	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		now := time.Now()
		cpu := float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
		p.pressureMu.Lock()
		if !p.pressureTime.IsZero() {
			pressure.CPUPercent = (cpu - p.pressureCPU) / now.Sub(p.pressureTime).Seconds() / float64(runtime.NumCPU()) * 100
		}
		p.pressureCPU = cpu
		p.pressureTime = now
		p.pressureMu.Unlock()
	}
	seen := map[string]bool{}
	for _, worker := range p.workerDefinitions() {
		if worker.Type != "http_fetcher" || seen[worker.Inbox] {
			continue
		}
		seen[worker.Inbox] = true
		if metrics := pressure.ResourceMetrics[worker.Inbox]; metrics != nil {
			if ready, native := metrics["admission_ready"]; native {
				pressure.FetchPending += ready
				continue
			}
		}
		if q, ok := p.resources[worker.Inbox].(interface {
			Counts() (map[string]int64, error)
		}); ok {
			if counts, e := q.Counts(); e == nil {
				pressure.FetchPending += counts["pending"]
			} else {
				pressure.Health = "fetch queue unavailable: " + worker.Inbox
			}
		}
	}

	for _, resource := range p.resources {
		_, legacy := resource.(frontier.FrontierStore)
		_, native := resource.(interface{ FrontierResource() })
		if legacy || native {
			if source, ok := resource.(interface {
				Counts() (map[string]int64, error)
			}); ok {
				if counts, e := source.Counts(); e == nil {
					pressure.Frontier = counts
				} else {
					pressure.Health = "frontier counts unavailable"
				}
			}
		}

		if h, ok := resource.(interface{ Health() string }); ok {
			if e := h.Health(); e != "" {
				pressure.Health = e
			}
		}
	}
	if h := p.app.Config.HTTPClient.Protection.Health(); h != "" {
		pressure.Health = h
	}
	return pressure
}

// Missing output files use their closest existing parent on the same mount.
func diskFreeMB(path string) (float64, error) {
	path = filepath.Clean(path)
	for {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(path, &fs); err == nil {
			return float64(fs.Bavail) * float64(fs.Bsize) / (1 << 20), nil
		} else if !os.IsNotExist(err) {
			return 0, err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, os.ErrNotExist
		}
		path = parent
	}
}
