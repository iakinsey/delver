package main

// Offline resident-scheduler screen. This executable has no fetcher, proxy,
// network listener, production workspace constructor or page-content inputs.
import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	mode := flag.String("mode", "", "project, records, prepare-cold, screen, or lifecycle")
	resumeCold := flag.Bool("resume-cold", false, "resume an interrupted isolated cold import with the identical source and policy")
	coldRoot := flag.String("cold-root", "", "isolated disposable working copy for lifecycle screen")
	familyModel := flag.String("family-model", "", "old-native or resident family owner")
	familySteps := flag.Int("family-steps", 200, "synthetic family observations on captured state")
	appendJournal := flag.Bool("append-journal", false, "experimental durable append ownership with bounded cold projection")
	requestOwner := flag.Bool("resident-requests", false, "retain complete active requests with each origin owner; no cold reads during ordinary selection")
	seconds := flag.Int("seconds", 60, "offline lifecycle measurement duration")
	input := flag.String("input", "", "immutable captured primary export, or protected resident projection")
	policyPath := flag.String("policy", "", "current recovery policy")
	rulesPath := flag.String("rules", "", "captured protection state")
	output := flag.String("output", "", "new isolated output path")
	sourceSHA := flag.String("source-sha", "", "verified projected input SHA256 for fixture preparation")
	shardCount := flag.Int("shards", 1, "physical owners:1,2,4,8; shared total memory budget")
	budget := flag.Int64("resident-mib", 32, "total resident working memory screening bound")
	flag.Parse()
	if *input == "" || *policyPath == "" || *output == "" {
		return errors.New("input, policy and new output required")
	}
	raw, err := os.ReadFile(*policyPath)
	if err != nil {
		return err
	}
	var policy protection.RecoveryPolicy
	if err = json.Unmarshal(raw, &policy); err != nil {
		return err
	}
	if err = policy.Validate(); err != nil {
		return err
	}
	if *mode == "family-screen" {
		return familyScreen(*input, *output, *rulesPath, *familyModel, *familySteps, policy)
	}
	if *mode == "reset-screen" {
		return resetScreen(*coldRoot, *output)
	}
	if *mode == "lifecycle" {
		return lifecycleScreen(*input, *output, *coldRoot, *seconds, *appendJournal, policy.Digest, lifecycleOptions{Requests: *requestOwner, ResidentBudget: *budget << 20})
	}
	if *mode == "project-owners" {
		return projectActive(*input, *output, policy, true)
	}
	if *mode == "project" {
		return project(*input, *output, policy)
	}
	if *mode == "records" {
		return projectRecords(*input, *output, policy)
	}
	if *mode == "prepare-cold" {
		return prepareCold(*input, *output, *rulesPath, *sourceSHA, *shardCount, policy, *resumeCold)
	}
	if *mode != "screen" || *rulesPath == "" {
		return errors.New("screen requires captured protection rules")
	}
	if err = os.Mkdir(*output, 0700); err != nil {
		return err
	}
	raw, err = os.ReadFile(*rulesPath)
	if err != nil {
		return err
	}
	var rules protection.State
	if err = json.Unmarshal(raw, &rules); err != nil {
		return err
	}
	path := filepath.Join(*output, "policy.sqlite")
	if err = protection.CreateReplayPolicy(path, rules, policy); err != nil {
		return err
	}
	p, err := protection.Open(path)
	if err != nil {
		return err
	}
	defer p.Close()
	file, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	scan := bufio.NewScanner(io.TeeReader(file, h))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	var initial []lab.ResidentChange
	for scan.Scan() {
		var c lab.ResidentChange
		if err = json.Unmarshal(scan.Bytes(), &c); err != nil {
			return err
		}
		if err = p.Check(c.Row.URI); err != nil {
			return err
		}
		if len(c.Row.Payload) != 0 && !bytes.Equal(bytes.TrimSpace(c.Row.Payload), []byte("null")) {
			return errors.New("resident projection contains opaque payload")
		}
		c.Row.Payload = nil
		initial = append(initial, c)
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if len(initial) == 0 {
		return errors.New("no captured active work")
	}
	source := hex.EncodeToString(h.Sum(nil))
	// The primitive owns32MiB resident scheduling and32MiB durable read/write
	// caches: the64MiB total is held constant, not multiplied by physical shards.

	manifest, err := lab.NewManifest("pebble", source, *shardCount, 32<<20)
	if err != nil {
		return err
	}
	groups := make([][]lab.ResidentChange, *shardCount)
	for _, row := range initial {
		owner, err := manifest.RouteCanonicalSite(row.Row.Site)
		if err != nil {
			return err
		}
		groups[owner.Shard] = append(groups[owner.Shard], row)
	}
	pool := lab.NewResidentMemory(*budget << 20)
	var engines []*lab.Pebble
	var actors []*lab.ResidentShard
	defer func() {
		for _, actor := range actors {
			actor.Close()
		}
		for _, engine := range engines {
			engine.Close()
		}
	}()
	start := time.Now()
	for i, group := range groups {
		e, err := lab.OpenPebble(filepath.Join(*output, fmt.Sprintf("owner-%02d", i)), (32<<20)/int64(*shardCount))
		if err != nil {
			return err
		}
		engines = append(engines, e)
		actor, err := lab.OpenResidentShard(context.Background(), e, source, group, *budget<<20, p, pool)
		if err != nil {
			return err
		}
		actors = append(actors, actor)
	}
	groups = nil
	bootstrap := time.Since(start)
	origins := map[string]bool{}
	for _, c := range initial {
		origins[c.Row.Origin] = true
	}
	activeCount, originCount := len(initial), len(origins)
	types := []struct {
		name  string
		class int
	}{{"b", 0}, {"d", 0}, {"h", 0}, {"b", 1}, {"d", 1}, {"h", 1}, {"t", 2}, {"t", 3}}
	expectedByStream := map[string][]lab.Head{}
	for _, stream := range types {
		expectedByStream[fmt.Sprintf("%s/%d", stream.name, stream.class)] = expectedHeads(initial, stream.name, stream.class, 16)
	}
	initial = nil
	origins = nil
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	result := map[string]interface{}{"scope": "scheduling primitive only; no useful-page throughput or worker integration claim", "source_sha256": source, "policy_digest": policy.Digest, "active_records": activeCount, "active_origins": originCount, "physical_shards": *shardCount, "shared_resident_accounted_bytes": pool.Used(), "shared_resident_peak_bytes": pool.Peak(), "resident_budget_bytes": *budget << 20, "database_cache_budget_bytes": 32 << 20, "bootstrap_ms": float64(bootstrap) / float64(time.Millisecond), "heap_after_gc_bytes": memory.HeapAlloc, "memory_scope": "whole primitive process after releasing parsed input; includes policy, engine caches and actor state"}
	distributions := map[string]interface{}{}
	for _, stream := range types {
		var times []float64
		expected := expectedByStream[fmt.Sprintf("%s/%d", stream.name, stream.class)]
		for i := 0; i < 200; i++ {
			start = time.Now()
			heads, err := selectOwners(actors, stream.name, stream.class, 16, 1)
			elapsed := float64(time.Since(start)) / float64(time.Millisecond)
			if err != nil {
				return err
			}
			if !sameHeads(heads, expected) {
				return fmt.Errorf("resident ordering differs from captured directory in stream%s/%d", stream.name, stream.class)
			}
			times = append(times, elapsed)
		}
		sort.Float64s(times)
		distributions[fmt.Sprintf("%s/%d", stream.name, stream.class)] = map[string]float64{"p50_ms": times[len(times)/2], "p95_ms": times[len(times)*95/100], "p99_ms": times[len(times)*99/100], "max_ms": times[len(times)-1]}
	}
	result["selection_including_owner_handoff"] = distributions
	result["ordering_verified_against_captured_keys"] = true
	return json.NewEncoder(os.Stdout).Encode(result)
}
func project(input, output string, policy protection.RecoveryPolicy) error {
	return projectActive(input, output, policy, false)
}
func projectActive(input, output string, policy protection.RecoveryPolicy, allActive bool) (err error) {
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil {
			os.Remove(output)
		}
	}()
	capture, projection := sha256.New(), sha256.New()
	writer := bufio.NewWriter(io.MultiWriter(out, projection))
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	scan := bufio.NewScanner(io.TeeReader(f, capture))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	var total, active, blocked int64
	encoder := json.NewEncoder(writer)
	for scan.Scan() {
		total++
		row, err := lab.ProjectPrimary(scan.Bytes())
		if err != nil {
			return err
		}
		state := "pending"
		if !row.Queued {
			if !allActive {
				continue
			}
			var candidate struct {
				State    string `json:"state"`
				Terminal int64  `json:"terminal"`
			}
			if err = json.Unmarshal(row.Payload, &candidate); err != nil {
				return err
			}
			if candidate.Terminal != 0 || candidate.State != "reserved" && candidate.State != "dispatched" && candidate.State != "retry_wait" {
				continue
			}
			state = candidate.State
		}
		if matcher.Matches(row.URI) {
			blocked++
			continue
		}
		row.Payload = nil
		c := lab.ResidentChange{Row: row, State: state}
		if err = encoder.Encode(c); err != nil {
			return err
		}
		active++
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if err = writer.Flush(); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	proof := map[string]interface{}{"complete": true, "scope": "protected captured active scheduling metadata, not complete frontier or cold request payloads", "input_sha256": hex.EncodeToString(capture.Sum(nil)), "projection_sha256": hex.EncodeToString(projection.Sum(nil)), "records_read": total, "active_records": active, "include_reservations_dispatch_retries": allActive, "blocked_records_excluded": blocked, "policy_digest": policy.Digest}
	return json.NewEncoder(os.Stdout).Encode(proof)
}
func expectedHeads(initial []lab.ResidentChange, strategy string, class, limit int) []lab.Head {
	byOrigin := map[string]lab.Head{}
	for _, c := range initial {
		if c.Row.Class != class || c.State != "pending" {
			continue
		}
		order := c.Row.Orders[strategy]
		if len(order) == 0 {
			continue
		}
		head := lab.Head{ID: c.Row.ID, Origin: c.Row.Origin, Site: c.Row.Site, Order: order}
		old, ok := byOrigin[head.Origin]
		if !ok || bytes.Compare(order, old.Order) < 0 || bytes.Equal(order, old.Order) && head.ID < old.ID {
			byOrigin[head.Origin] = head
		}
	}
	var out []lab.Head
	for _, h := range byOrigin {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if n := bytes.Compare(out[i].Order, out[j].Order); n != 0 {
			return n < 0
		}
		a, b := sha256.Sum256([]byte(out[i].Origin)), sha256.Sum256([]byte(out[j].Origin))
		return bytes.Compare(a[:], b[:]) < 0
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
func sameHeads(a, b []lab.Head) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Origin != b[i].Origin || !bytes.Equal(a[i].Order, b[i].Order) {
			return false
		}
	}
	return true
}

// projectRecords retains only the typed frontier request/lifecycle schema. It
// excludes raw response objects and page analyses; unknown fields fail visibly.
func projectRecords(input, output string, policy protection.RecoveryPolicy) (err error) {
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, out.Close())
		if err != nil {
			os.Remove(output)
		}
	}()
	inputHash, outputHash := sha256.New(), sha256.New()
	writer := bufio.NewWriter(io.MultiWriter(out, outputHash))
	encoder := json.NewEncoder(writer)
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	scan := bufio.NewScanner(io.TeeReader(f, inputHash))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	var read, retained, blocked, sanitized int64
	var maximum uint64
	for scan.Scan() {
		read++
		row, err := lab.ProjectPrimary(scan.Bytes())
		if err != nil {
			return err
		}
		var watermark struct {
			Sequence int64 `json:"sequence"`
		}
		if err = json.Unmarshal(row.Payload, &watermark); err != nil {
			return err
		}
		if watermark.Sequence > 0 {
			maximum = max(maximum, uint64(watermark.Sequence))
		}
		if matcher.Matches(row.URI) {
			blocked++
			continue
		}
		candidate, err := lab.ValidateResidentRecord(row)
		if err != nil {
			return err
		}
		changed := false
		for _, ref := range []*string{&candidate.Request.Origin, &candidate.Request.ScopeRoot} {
			if *ref != "" && matcher.Matches(*ref) {
				*ref = ""
				changed = true
			}
		}
		if changed {
			candidate.Request.URI = ""
			row.Payload, err = json.Marshal(candidate)
			if err != nil {
				return err
			}
			sanitized++
		}
		if err = encoder.Encode(row); err != nil {
			return err
		}
		retained++
	}
	if err = scan.Err(); err != nil {
		return err
	}
	if err = writer.Flush(); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"complete": true, "scope": "typed cold request/lifecycle metadata; no response bodies, plaintext features or n-grams", "records_read": read, "max_sequence": maximum, "records_retained": retained, "blocked_records_excluded": blocked, "records_with_sanitized_source_refs": sanitized, "input_sha256": hex.EncodeToString(inputHash.Sum(nil)), "output_sha256": hex.EncodeToString(outputHash.Sum(nil)), "policy_digest": policy.Digest})
}

// Each owner returns at most the global requested count; their sorted heads
// contain the global top count. This primitive tests an all-ready cohort.
// Worker integration must also carry bounded visit counts and admission epochs.
func selectOwners(actors []*lab.ResidentShard, strategy string, class, limit int, epoch uint64) ([]lab.Head, error) {
	rows := make([][]lab.Head, len(actors))
	errs := make([]error, len(actors))
	var wait sync.WaitGroup
	for i, actor := range actors {
		wait.Add(1)
		go func(i int, actor *lab.ResidentShard) {
			defer wait.Done()
			rows[i], errs[i] = actor.Select(context.Background(), strategy, class, limit, epoch, func(string) bool { return true })
		}(i, actor)
	}
	wait.Wait()
	var out []lab.Head
	for i, part := range rows {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out = append(out, part...)
	}
	sort.Slice(out, func(i, j int) bool {
		if n := bytes.Compare(out[i].Order, out[j].Order); n != 0 {
			return n < 0
		}
		a, b := sha256.Sum256([]byte(out[i].Origin)), sha256.Sum256([]byte(out[j].Origin))
		return bytes.Compare(a[:], b[:]) < 0
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
