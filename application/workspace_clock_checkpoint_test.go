package application

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
)

func clockFixture(t *testing.T) *Workspace {
	t.Helper()
	w := &Workspace{root: t.TempDir(), registryVersion: 3, settings: WorkspaceSettings{Revision: 1, Execution: flow.DefaultExecutionLimits()}, records: map[string]*CrawlRecord{}}
	w.records["crawl"] = &CrawlRecord{ID: "crawl", Definition: DefaultCrawlDefinition(), Runs: []CrawlRun{{ID: "run", Elapsed: 10, Definition: DefaultCrawlDefinition()}}, Expert: &config.Application{Config: config.LoadConfig(), Resources: []config.Resource{{Name: "custom", Type: "custom", Parameters: json.RawMessage(`{"integer":18446744073709551615}`)}}}}
	if err := w.saveLocked(); err != nil {
		t.Fatal(err)
	}
	return w
}
func readClockFixture(t *testing.T, w *Workspace) *Workspace {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	if err != nil {
		t.Fatal(err)
	}
	next := &Workspace{root: w.root}
	if err = next.loadRegistry(raw); err != nil {
		t.Fatal(err)
	}
	if err = next.loadRunClocks(); err != nil {
		t.Fatal(err)
	}
	return next
}
func TestRuntimeClockPreservesElapsedWithoutRewritingConfiguration(t *testing.T) {
	w := clockFixture(t)
	record := w.records["crawl"]
	start := time.Now()
	slot := &crawlSlot{clockRunning: true, clockMark: start}
	w.accountTimeLocked(record, slot, start.Add(time.Second))
	if w.dirty || !w.clockDirty {
		t.Fatal("elapsed marked configuration dirty")
	}
	if err := w.saveRunClocksLocked(); err != nil {
		t.Fatal(err)
	}
	if w.registryVersion != 5 {
		t.Fatal("older binaries were not fenced")
	}
	base, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	if err != nil {
		t.Fatal(err)
	}
	w.accountTimeLocked(record, slot, start.Add(3*time.Second))
	if err = w.saveRunClocksLocked(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	if err != nil || string(base) != string(after) {
		t.Fatal("clock pulse rewrote saved configuration", err)
	}
	if next := readClockFixture(t, w); next.records["crawl"].Runs[0].Elapsed != 3*int64(time.Second)+10 {
		t.Fatal("restart lost elapsed time")
	}
	if !strings.Contains(string(after), "18446744073709551615") {
		t.Fatal("custom integer changed")
	}
	slot.clockRunning = false
	w.accountTimeLocked(record, slot, start.Add(time.Hour))
	if w.clockDirty {
		t.Fatal("paused/downtime marked active elapsed")
	}
	if err = w.saveLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(w.root, "runtime-clock.json")); !os.IsNotExist(err) {
		t.Fatal("full checkpoint retained stale overlay", err)
	}
	if next := readClockFixture(t, w); next.records["crawl"].Runs[0].Elapsed != record.Runs[0].Elapsed {
		t.Fatal("compaction lost elapsed")
	}
}
func TestRuntimeClockRejectsCorruptionAndIgnoresOtherRuns(t *testing.T) {
	w := clockFixture(t)
	w.registryVersion = 5
	if err := w.saveLocked(); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"version":2,"runs":{}}`, `{"version":1,"runs":{"crawl":{"run":"run","elapsed_ns":-1}}}`, `{`} {
		if err := os.WriteFile(filepath.Join(w.root, "runtime-clock.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := w.loadRunClocks(); err == nil {
			t.Fatal("invalid checkpoint accepted")
		}
	}
	raw := `{"version":1,"runs":{"crawl":{"run":"old-run","elapsed_ns":9007199254740993},"deleted-crawl":{"run":"run","elapsed_ns":123}}}`
	if err := os.WriteFile(filepath.Join(w.root, "runtime-clock.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.loadRunClocks(); err != nil {
		t.Fatal(err)
	}
	if w.records["crawl"].Runs[0].Elapsed != 10 || len(w.clocks) != 0 {
		t.Fatal("old run or deleted crawl resurrected")
	}
}
func TestRuntimeClockFailureIsVisibleAndRetryable(t *testing.T) {
	w := clockFixture(t)
	w.registryVersion = 5
	if err := w.saveLocked(); err != nil {
		t.Fatal(err)
	}
	w.clockDirty = true
	w.clocks = map[string]runClock{"crawl": {Run: "run", Elapsed: 9007199254740993}}
	path := filepath.Join(w.root, "runtime-clock.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.saveRunClocksLocked(); err == nil || !w.clockDirty || w.persistenceError == "" {
		t.Fatal("checkpoint error hidden", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := w.saveRunClocksLocked(); err != nil || w.clockDirty || w.persistenceError != "" {
		t.Fatal("checkpoint did not recover", err)
	}
	if next := readClockFixture(t, w); next.records["crawl"].Runs[0].Elapsed != 9007199254740993 {
		t.Fatal("elapsed integer lost precision")
	}
}
