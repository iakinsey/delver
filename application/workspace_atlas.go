package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var atlasGeneration = make(chan struct{}, 1)

type atlasJob struct {
	ProtectionDigest string
	ID               string `json:"id"`
	State            string `json:"state"`
	Phase            string `json:"phase"`
	Error            string `json:"error,omitempty"`
	cancel           context.CancelFunc
	done             chan struct{}
}

const filteredAtlasSuffix = ".traps"

func (w *Workspace) handleAtlas(ctx context.Context, sourcePath, action string, raw json.RawMessage, hideTraps bool, excludedSites []string) (result interface{}, resultErr error) {
	snapshotPath := sourcePath + ".atlas.sqlite"
	if hideTraps {
		snapshotPath += filteredAtlasSuffix
	}
	epoch := report.AtlasEpoch(snapshotPath)
	if err := w.protection.HealthError(); err != nil {
		return nil, err
	}
	digest := w.protection.DestinationDigest()
	if action != "atlas_generate" && action != "atlas_cancel" && action != "atlas_status" {
		info, err := report.ReadAtlasInfo(ctx, snapshotPath)
		if err != nil {
			return nil, err
		}
		if !w.atlasPolicyCompatible(info) {
			return nil, fmt.Errorf("protection policy changed; regenerate network")
		}
		defer func() {
			if resultErr == nil && (digest != w.protection.DestinationDigest() || epoch != report.AtlasEpoch(snapshotPath)) {
				result = nil
				resultErr = fmt.Errorf("graph invalidated by protection cleanup")
			}
		}()
	}
	path := snapshotPath
	var req struct {
		Options *report.AtlasOptions `json:"options"`
		report.AtlasViewport
		HostID    int64   `json:"host_id"`
		Direction string  `json:"direction"`
		Offset    int     `json:"offset"`
		Query     string  `json:"query"`
		Z         int     `json:"z"`
		X         float64 `json:"x"`
		Y         float64 `json:"y"`
		Radius    float64 `json:"radius"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	switch action {
	case "atlas_members":
		return report.AtlasMembers(ctx, path, req.Snapshot, req.HostID, req.Query, req.Offset)
	case "atlas_generate":
		o := report.DefaultAtlasOptions()
		if req.Options != nil {
			o = *req.Options
		}
		if err := o.Validate(); err != nil {
			return nil, err
		}
		w.mu.Lock()
		if w.closing {
			w.mu.Unlock()
			return nil, fmt.Errorf("workspace is shutting down")
		}
		if w.atlasJobs == nil {
			w.atlasJobs = map[string]*atlasJob{}
		}
		if j := w.atlasJobs[path]; j != nil && j.State == "running" {
			w.mu.Unlock()
			return nil, fmt.Errorf("graph generation already running")
		}
		select {
		case atlasGeneration <- struct{}{}:
		default:
			w.mu.Unlock()
			return nil, fmt.Errorf("another graph is generating; retry after completion")
		}
		jobctx, cancel := context.WithTimeout(w.ctx, 30*time.Minute)
		j := &atlasJob{ProtectionDigest: digest, ID: string(types.NewV4()), State: "running", Phase: "Starting", cancel: cancel, done: make(chan struct{})}
		w.atlasJobs[path] = j
		w.background.Add(1)
		w.mu.Unlock()
		// Open a dedicated handle: the request handle closes when this RPC returns.
		_, statErr := os.Stat(sourcePath)
		source, err := report.Open(sourcePath, os.IsNotExist(statErr))
		if err != nil {
			cancel()
			<-atlasGeneration
			w.mu.Lock()
			delete(w.atlasJobs, path)
			w.mu.Unlock()
			close(j.done)
			w.background.Done()
			return nil, err
		}
		source.SetProtection(w.protection)
		go func() {
			defer w.background.Done()
			defer close(j.done)
			defer cancel()
			defer source.Close()
			defer func() { <-atlasGeneration }()
			_, err := source.GenerateFilteredAtlas(jobctx, path, j.ID, o, excludedSites, func(phase string) { w.mu.Lock(); j.Phase = phase; w.mu.Unlock() })
			w.mu.Lock()
			defer w.mu.Unlock()
			j.State = "completed"
			j.Phase = "Ready"
			if err != nil {
				j.State = "failed"
				j.Phase = ""
				j.Error = err.Error()
				if jobctx.Err() != nil {
					j.State = "cancelled"
				}
			}
		}()
		return map[string]interface{}{"id": j.ID, "state": "running", "phase": "Starting"}, nil
	case "atlas_cancel":
		w.mu.Lock()
		defer w.mu.Unlock()
		if j := w.atlasJobs[path]; j != nil && j.State == "running" {
			j.cancel()
		}
		return map[string]bool{"cancelled": true}, nil
	case "atlas_status":
		out := map[string]interface{}{"defaults": report.DefaultAtlasOptions(), "job": nil, "snapshot": nil}
		w.mu.Lock()
		if j := w.atlasJobs[path]; j != nil {
			out["job"] = map[string]string{"id": j.ID, "state": j.State, "phase": j.Phase, "error": j.Error}
		}
		w.mu.Unlock()
		if _, err := os.Stat(path); err == nil {
			info, err := report.ReadAtlasInfo(ctx, path)
			if err != nil {
				return nil, err
			}
			if w.atlasPolicyCompatible(info) {
				out["snapshot"] = info
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		return out, nil
	case "atlas_tile":
		if req.X != math.Trunc(req.X) || req.Y != math.Trunc(req.Y) {
			return nil, fmt.Errorf("tile coordinates must be integers")
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return report.AtlasTile(c, path, report.AtlasTileRequest{Snapshot: req.Snapshot, Z: req.Z, X: int(req.X), Y: int(req.Y), SelectedHost: req.SelectedHost})
	case "atlas_pick":
		return report.AtlasPick(ctx, path, req.Snapshot, req.X, req.Y, req.Radius)
	case "atlas_view":
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return report.AtlasView(c, path, req.AtlasViewport)
	case "atlas_host":
		return report.AtlasInspect(ctx, path, req.Snapshot, req.HostID, req.Direction, req.Offset)
	case "atlas_search":
		return report.AtlasSearch(ctx, path, req.Query, req.Snapshot)
	}
	return nil, fmt.Errorf("unknown graph action")
}

func (w *Workspace) atlasPolicyCompatible(info report.AtlasInfo) bool {
	return info.ProtectionDigest == w.protection.DestinationDigest() ||
		info.ProtectionDigest == "" && !w.protection.HasDestinationBlocks()
}

// Physical report cleanup removes only snapshots from an older protection
// policy. Current filtered graphs and their generators remain available.
func (w *Workspace) cleanupProtectionAtlases(ctx context.Context, root string) error {
	digest := w.protection.DestinationDigest()
	w.mu.Lock()
	var stopped []*atlasJob
	for path, job := range w.atlasJobs {
		if (path == root+".atlas.sqlite" || path == root+".atlas.sqlite"+filteredAtlasSuffix) && job.ProtectionDigest != digest && job.State == "running" {
			job.cancel()
			stopped = append(stopped, job)
		}
	}
	w.mu.Unlock()
	for _, job := range stopped {
		select {
		case <-job.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return report.WithAtlasPublication(func() error {
		w.mu.Lock()
		defer w.mu.Unlock()
		return removeProtectionAtlasArtifacts(root, func(path string) bool {
			for _, suffix := range []string{"", filteredAtlasSuffix} {
				base := root + ".atlas.sqlite" + suffix
				if path == base || path == base+"-wal" || path == base+"-shm" {
					info, err := report.ReadAtlasInfo(ctx, base)
					return err == nil && w.atlasPolicyCompatible(info)
				}
				if job := w.atlasJobs[base]; job != nil && job.State == "running" && job.ProtectionDigest == w.protection.DestinationDigest() {
					temp := base + "." + job.ID + ".tmp"
					if path == temp || path == temp+"-journal" {
						return true
					}
				}
			}
			return false
		})
	})
}

// Deletion waits for cancellation before removing a run directory, preventing
// an in-flight generator from recreating files after deletion.
func (w *Workspace) cancelAtlases(root string) {
	w.mu.Lock()
	jobs := []*atlasJob{}
	for path, j := range w.atlasJobs {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) || strings.HasPrefix(path, root+".") {
			if j.State == "running" {
				j.cancel()
			}
			jobs = append(jobs, j)
			delete(w.atlasJobs, path)
		}
	}
	w.mu.Unlock()
	for _, j := range jobs {
		<-j.done
	}
}
