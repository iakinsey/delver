package main

// Captured family state with deterministic synthetic observations. This screens
// metadata ownership, not full crawler throughput or detection-corpus coverage.
import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"syscall"
	"time"

	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

type familyScreenEngine struct {
	lab.Engine
	bytes, commits, mutations int64
}

func (e *familyScreenEngine) Commit(ctx context.Context, rows []lab.Mutation) error {
	err := e.Engine.Commit(ctx, rows)
	if err == nil {
		e.commits++
		e.mutations += int64(len(rows))
		for _, row := range rows {
			e.bytes += int64(len(row.Key) + len(row.Value))
		}
	}
	return err
}
func familyCPU() time.Duration {
	var r syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &r)
	return time.Duration(r.Utime.Sec+r.Stime.Sec)*time.Second + time.Duration(r.Utime.Usec+r.Stime.Usec)*time.Microsecond
}
func familyScreen(input, output, rulesPath, model string, steps int, policy protection.RecoveryPolicy) error {
	if model != "old-native" && model != "resident" {
		return errors.New("family-model must be old-native or resident")
	}
	if steps < 200 || steps > 2000 {
		return errors.New("200–2000 family steps required to include checkpoints")
	}
	if err := os.Mkdir(output, 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile(rulesPath)
	if err != nil {
		return err
	}
	var rules protection.State
	if err = json.Unmarshal(raw, &rules); err != nil {
		return err
	}
	policyPath := filepath.Join(output, "policy.sqlite")
	if err = protection.CreateReplayPolicy(policyPath, rules, policy); err != nil {
		return err
	}
	p, err := protection.Open(policyPath)
	if err != nil {
		return err
	}
	defer p.Close()
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 128<<20)
	var selected struct {
		Key   string
		Value trap.Family
	}
	var total, blocked, eligible int64
	for scan.Scan() {
		hash.Write(scan.Bytes())
		hash.Write([]byte{'\n'})
		var row struct {
			Key   string
			Value trap.Family
		}
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			return err
		}
		total++
		if len(row.Value.Signature) != 64 || len(row.Value.Observations) == 0 {
			continue
		}
		refs := []string{}
		for _, sample := range row.Value.Observations {
			refs = append(refs, sample.URI, site.HTTPURL(sample.Site))
		}
		for k := range row.Value.SitePatterns {
			refs = append(refs, site.HTTPURL(k))
		}
		for _, d := range row.Value.Destinations {
			refs = append(refs, site.HTTPURL(d))
		}
		if err = p.GuardMany(refs, func() error { return nil }); errors.Is(err, protection.ErrBlocked) {
			blocked++
			continue
		} else if err != nil {
			return err
		}
		eligible++
		if selected.Key == "" {
			selected = row
		}
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if selected.Key == "" {
		return errors.New("no eligible captured family under current policy")
	}
	source := hex.EncodeToString(hash.Sum(nil))
	baselineRaw, err := json.Marshal(selected.Value)
	if err != nil {
		return err
	}
	var expected trap.Family
	if err = json.Unmarshal(baselineRaw, &expected); err != nil {
		return err
	}
	settings := trap.Default()
	base, err := lab.OpenPebble(filepath.Join(output, "owner"), 16<<20)
	if err != nil {
		return err
	}
	defer base.Close()
	e := &familyScreenEngine{Engine: base}
	ctx := context.Background()
	var resident *lab.ResidentTrapFamily
	var digest string
	if model == "resident" {
		resident, err = lab.OpenResidentTrapFamily(ctx, e, p, selected.Key, selected.Value, settings)
	} else {
		digest, err = (lab.FamilyParts{Engine: e}).ApplyTrap(ctx, selected.Key, selected.Value, "", "initial")
	}
	if err != nil {
		return err
	}
	observations := make([]trap.Observation, steps)
	for i := range observations {
		sample := selected.Value.Observations[i%len(selected.Value.Observations)]
		patterns := selected.Value.SitePatterns[sample.Site]
		if len(patterns) == 0 {
			patterns = selected.Value.Patterns
		}
		if len(patterns) > 64 {
			patterns = patterns[:64]
		}
		destinations := selected.Value.Destinations
		if len(destinations) > 32 {
			destinations = destinations[:32]
		}
		observations[i] = trap.Observation{URI: sample.URI, Site: sample.Site, Signature: append(trap.HashVector(nil), selected.Value.Signature...), Patterns: append(trap.HashVector(nil), patterns...), Destinations: append([]string(nil), destinations...), Targets: trap.HashVector{uint64(i + 1), uint64(i + steps + 1)}, CrossSiteLinks: sample.CrossSiteLinks, Links: max(20, sample.Links), Tokens: 100}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	e.bytes = 0
	e.commits = 0
	e.mutations = 0
	cpu := familyCPU()
	begin := time.Now()
	var times []float64
	for i, o := range observations {
		started := time.Now()
		id := fmt.Sprintf("synthetic-observation-%d", i)
		if model == "resident" {
			_, err = resident.Observe(ctx, id, o)
		} else {
			family, _, loadErr := (lab.FamilyParts{Engine: e}).LoadTrap(ctx, selected.Key)
			if loadErr != nil {
				return loadErr
			}
			advance := trap.AdvanceFamily(family, o, &settings)
			err = p.GuardMany([]string{o.URI, site.HTTPURL(o.Site)}, func() error {
				var writeErr error
				digest, writeErr = (lab.FamilyParts{Engine: e}).ApplyTrap(ctx, selected.Key, advance.Family, digest, id)
				return writeErr
			})
		}
		if err != nil {
			return err
		}
		times = append(times, float64(time.Since(started))/float64(time.Millisecond))
	}
	elapsed := time.Since(begin)
	cpu = familyCPU() - cpu
	runtime.ReadMemStats(&after)
	for _, o := range observations {
		expected = trap.AdvanceFamily(expected, o, &settings).Family
	}
	var actual trap.Family
	if model == "resident" {
		actual, err = resident.Snapshot()
	} else {
		actual, _, err = (lab.FamilyParts{Engine: e}).LoadTrap(ctx, selected.Key)
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(actual, expected) {
		return errors.New("family evidence differs from existing reducer after captured-state workload")
	}
	maintenanceStart := time.Now()
	maintenanceEvents := 0
	if model == "resident" {
		var cursor []byte
		for {
			next, n, err := resident.CleanupEvents(ctx, cursor)
			if err != nil {
				return err
			}
			maintenanceEvents += n
			cursor = next
			if n == 0 {
				break
			}
		}
	}
	maintenanceMS := float64(time.Since(maintenanceStart)) / float64(time.Millisecond)
	// Reopen the logical owner after checkpoint/old-event removal. A replay must
	// retain the exact final evidence; no fetch or new protection incident occurs.
	if model == "resident" {
		restored, err := lab.OpenResidentTrapFamily(ctx, e, p, selected.Key, selected.Value, settings)
		if err != nil {
			return err
		}
		restoredState, err := restored.Snapshot()
		if err != nil || !reflect.DeepEqual(restoredState, expected) {
			return errors.New("family recovery changed evidence")
		}
	}
	sort.Float64s(times)
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"scope": "one captured protected family, synthetic typed observations; no fetching, complete detector or crawler throughput claim", "model": model, "input_sha256": source, "policy_digest": policy.Digest, "families_examined": total, "families_blocked": blocked, "eligible_families": eligible, "family_baseline_bytes": len(baselineRaw), "steps": steps, "elapsed_seconds": elapsed.Seconds(), "cpu_seconds": cpu.Seconds(), "allocated_bytes": after.TotalAlloc - before.TotalAlloc, "logical_write_bytes_including_event_cleanup": e.bytes, "commits_including_event_cleanup": e.commits, "mutations_including_event_cleanup": e.mutations, "observation_p50_ms": times[len(times)/2], "observation_p95_ms": times[len(times)*95/100], "observation_p99_ms": times[len(times)*99/100], "observation_max_ms": times[len(times)-1], "maintenance_events": maintenanceEvents, "maintenance_ms": maintenanceMS, "final_state_matches_existing_reducer": true, "settings": settings})
}
