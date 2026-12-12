package application

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Only elapsed time uses this overlay. Saved definitions, desired state,
// revisions and operations retain the synchronous full-registry path.
type runClock struct {
	Run     string `json:"run"`
	Elapsed int64  `json:"elapsed_ns"`
}
type clockCheckpoint struct {
	Version int                 `json:"version"`
	Runs    map[string]runClock `json:"runs"`
}

func (w *Workspace) loadRunClocks() error {
	raw, err := os.ReadFile(filepath.Join(w.root, "runtime-clock.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if w.registryVersion < 5 {
		return fmt.Errorf("runtime clock requires workspace schema 5")
	}
	var checkpoint clockCheckpoint
	if err = json.Unmarshal(raw, &checkpoint); err != nil {
		return fmt.Errorf("runtime clock: %w", err)
	}
	if checkpoint.Version != 1 || checkpoint.Runs == nil {
		return fmt.Errorf("unsupported runtime clock checkpoint")
	}
	w.clocks = map[string]runClock{}
	for id, clock := range checkpoint.Runs {
		if !validWorkspaceID(id) || !validWorkspaceID(clock.Run) || clock.Elapsed < 0 {
			return fmt.Errorf("invalid runtime clock identity or elapsed time")
		}
		record := w.records[id]
		if record == nil || len(record.Runs) == 0 {
			continue
		}
		run := &record.Runs[len(record.Runs)-1]
		if run.ID != clock.Run {
			continue
		}
		run.Elapsed = max(run.Elapsed, clock.Elapsed)
		w.clocks[id] = runClock{Run: run.ID, Elapsed: run.Elapsed}
	}
	return nil
}
func (w *Workspace) saveRunClocksLocked() (err error) {
	defer func() {
		if err != nil {
			w.persistenceError = err.Error()
			w.clockDirty = true
		} else {
			w.persistenceError = ""
			w.clockDirty = false
		}
	}()
	if w.registryVersion < 5 {
		raw, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
		if err != nil {
			return err
		}
		hash := sha256.Sum256(raw)
		if err = w.backupWorkspaceRegistry(raw, fmt.Sprintf("crawls-before-clocks-%x.json", hash[:8])); err != nil {
			return err
		}
		// Fence older binaries before any elapsed time can exist outside registry.
		w.registryVersion = 5
		return w.saveLocked()
	}
	raw, err := json.Marshal(clockCheckpoint{Version: 1, Runs: w.clocks})
	if err != nil {
		return err
	}
	path := filepath.Join(w.root, "runtime-clock.json")
	file, err := os.CreateTemp(w.root, ".clock-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	errClose := file.Close()
	if err == nil {
		err = errClose
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(w.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
