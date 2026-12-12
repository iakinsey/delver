package frontier

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
)

// Requires private, policy-checked capture fixtures in DELVER_FRONTIERLAB_POLICY,
// DELVER_FRONTIERLAB_FAMILIES and DELVER_FRONTIERLAB_PROJECTIONS. No HTTP occurs.
// Four real detector mutation callers reproduce writer contention; sleeps and
// fabricated lock-hold durations are intentionally absent.
func BenchmarkCapturedRepeatedMaintenance(b *testing.B) {
	var policy protection.RecoveryPolicy
	raw, err := os.ReadFile(os.Getenv("DELVER_FRONTIERLAB_POLICY"))
	if err != nil {
		b.Fatal(err)
	}
	if err = json.Unmarshal(raw, &policy); err != nil {
		b.Fatal(err)
	}
	if err = policy.Validate(); err != nil {
		b.Fatal(err)
	}
	policyDB := os.Getenv("DELVER_FRONTIERLAB_POLICY_DB")
	if policyDB == "" {
		b.Fatal("isolated protection database required")
	}
	activePolicy, err := protection.Open(policyDB)
	if err != nil {
		b.Fatal(err)
	}
	defer activePolicy.Close()
	if activePolicy.RecoveryPolicy().Digest != policy.Digest {
		b.Fatal("protection revisions differ")
	}
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	load := func(name string) []ReplayDetectorRecord {
		f, e := os.Open(os.Getenv(name))
		if e != nil {
			b.Fatal(e)
		}
		defer f.Close()
		scan := bufio.NewScanner(f)
		scan.Buffer(make([]byte, 64<<10), 8<<20)
		var out []ReplayDetectorRecord
		for scan.Scan() {
			var row ReplayDetectorRecord
			if e = json.Unmarshal(scan.Bytes(), &row); e != nil {
				b.Fatal(e)
			}
			_, changed, e := protection.SanitizeJSON(row.Value, match)
			if e != nil {
				b.Fatal(e)
			}
			if !changed {
				out = append(out, row)
			}
		}
		if e = scan.Err(); e != nil {
			b.Fatal(e)
		}
		return out
	}
	familyRows := load("DELVER_FRONTIERLAB_FAMILIES")
	eligibleFamilyCount := len(familyRows)
	if eligibleFamilyCount < 1 {
		b.Fatal("current-policy captured families required")
	}
	sort.SliceStable(familyRows, func(i, j int) bool { return len(familyRows[i].Value) > len(familyRows[j].Value) })
	familyRows = append([]ReplayDetectorRecord(nil), familyRows[:min(8, len(familyRows))]...)
	runtime.GC()
	var families []trap.Family
	for _, row := range familyRows {
		var f trap.Family
		if err = json.Unmarshal(row.Value, &f); err != nil {
			b.Fatal(err)
		}
		if len(f.Observations) == 0 {
			b.Fatal("captured family has no observation")
		}
		families = append(families, f)
	}
	projectionRows := load("DELVER_FRONTIERLAB_PROJECTIONS")
	if len(projectionRows) < 1 || len(projectionRows) > 128 {
		b.Fatal("1–128 captured projection records required")
	}
	updates := make([]repetition.Update, len(projectionRows))
	for i, row := range projectionRows {
		if err = ValidateReplayDetectorRecord(row.Key, row.Value); err != nil {
			b.Fatal(err)
		}
		if err = json.Unmarshal(row.Value, &updates[i]); err != nil {
			b.Fatal(err)
		}
	}
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: filepath.Join(b.TempDir(), "frontier"), CacheBudgetMB: 32, RepeatedPages: &settings})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.SetProtection(activePolicy)
	if err = s.update(func(tx *badger.Txn) error {
		for i, f := range families {
			encoded, e := encodeCompactTrapFamily(f)
			if e != nil {
				return e
			}
			if e = tx.Set([]byte(fmt.Sprintf("trap/family/%d", i)), encoded); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	reportPath := filepath.Join(b.TempDir(), "report.sqlite")
	writer, err := report.Open(reportPath, false)
	if err != nil {
		b.Fatal(err)
	}
	defer writer.Close()
	writer.SetProtection(activePolicy)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	native := os.Getenv("DELVER_FRONTIERLAB_RECEIVER_CHECKPOINT") == "true"
	if native {
		// Match the retained owner implementation: metadata reads consume a
		// published committed view, not Badger's pending-commit watermark.
		s.EnableEvidenceOwner()
	}
	piggyback := os.Getenv("DELVER_FRONTIERLAB_PIGGYBACK_RETIREMENT") == "true"
	priorityRetirement := os.Getenv("DELVER_FRONTIERLAB_PRIORITY_RETIREMENT") == "true"
	ownedRetirement := piggyback || priorityRetirement
	if ownedRetirement && !native {
		b.Fatal("piggyback retirement requires receiver checkpointing")
	}
	var receiver, retired, retirementPeak, retirementQueued atomic.Int64
	retirementSamples := make(chan float64, 1024)
	// Model the shard owner's next normal durable mutation consuming already
	// acknowledged retirement. This adds neither a timer nor another sync.
	normalUpdate := func(fn func(*badger.Txn) error) error {
		if priorityRetirement && receiver.Load() > retired.Load() {
			after := retired.Load()
			through := min(receiver.Load(), after+128)
			err := s.db.Update(func(tx *badger.Txn) error {
				for seq := after + 1; seq <= through; seq++ {
					if err := tx.Delete([]byte(fmt.Sprintf("repeated/projection/%020d", seq))); err != nil {
						return err
					}
				}
				return write(tx, "repeated/projected", through)
			})
			if err != nil {
				return err
			}
			retired.Store(through)
			queued := retirementQueued.Swap(0)
			if queued != 0 {
				retirementSamples <- float64(time.Now().UnixNano()-queued) / 1e6
			}
		}
		if fn == nil {
			if priorityRetirement {
				return nil
			}
			fn = func(*badger.Txn) error { return nil }
		}
		through := int64(0)
		err := s.update(func(tx *badger.Txn) error {
			if err := fn(tx); err != nil {
				return err
			}
			if !ownedRetirement {
				return nil
			}
			var after int64
			if err := repeatedRead(tx, "repeated/projected", &after); err != nil {
				return err
			}
			target := receiver.Load()
			if target <= after {
				return nil
			}
			through = min(target, after+128)
			for seq := after + 1; seq <= through; seq++ {
				if err := tx.Delete([]byte(fmt.Sprintf("repeated/projection/%020d", seq))); err != nil {
					return err
				}
			}
			return write(tx, "repeated/projected", through)
		})
		if err == nil && through > 0 {
			retired.Store(through)
			queued := retirementQueued.Swap(0)
			if queued != 0 {
				retirementSamples <- float64(time.Now().UnixNano()-queued) / 1e6
			}
		}
		return err
	}
	var next, mutations atomic.Int64
	failures := make(chan error, 4)
	var wg sync.WaitGroup
	preparedFamilies := os.Getenv("DELVER_FRONTIERLAB_PREPARED_FAMILIES") == "true"
	residentFamilies := os.Getenv("DELVER_FRONTIERLAB_RESIDENT_FAMILIES") == "true"
	if residentFamilies && !preparedFamilies {
		b.Fatal("resident family preparation requires prepared mutations")
	}
	type residentFamily struct {
		family  trap.Family
		encoded []byte
	}
	resident := make([]atomic.Pointer[residentFamily], len(families))
	for i, f := range families {
		encoded, e := encodeCompactTrapFamily(f)
		if e != nil {
			b.Fatal(e)
		}
		resident[i].Store(&residentFamily{f, encoded})
	}
	var preparedRetries atomic.Int64
	familyMutations := make([]atomic.Int64, len(families))
	p := trap.Default()
	for n := 0; n < 4; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1)-1) % len(families)
				prototype := families[i]
				last := prototype.Observations[len(prototype.Observations)-1]
				observation := trap.Observation{Site: last.Site, URI: last.URI, Patterns: prototype.Patterns, Targets: prototype.URLs, Destinations: prototype.Destinations, Links: last.Links, CrossSiteLinks: last.CrossSiteLinks}
				var e error
				if preparedFamilies {
					stale := errors.New("prepared family changed")
					for attempt := 0; attempt < 64; attempt++ {
						key := fmt.Sprintf("trap/family/%d", i)
						var previous []byte
						var f trap.Family
						if residentFamilies {
							state := resident[i].Load()
							previous = state.encoded
							f = trap.AdvanceFamilySnapshot(state.family, observation, &p).Family
						} else {
							e = s.view(func(tx *badger.Txn) error {
								item, err := tx.Get([]byte(key))
								if err != nil {
									return err
								}
								previous, err = item.ValueCopy(nil)
								if err != nil {
									return err
								}
								return read(tx, key, &f)
							})
							if e != nil {
								break
							}
							f = trap.AdvanceFamily(f, observation, &p).Family
						}
						var encoded []byte
						encoded, e = encodeCompactTrapFamily(f)
						if e != nil {
							break
						}
						s.mu.Lock()
						e = normalUpdate(func(tx *badger.Txn) error {
							item, err := tx.Get([]byte(key))
							if err != nil {
								return err
							}
							err = item.Value(func(actual []byte) error {
								if !bytes.Equal(actual, previous) {
									return stale
								}
								return nil
							})
							if err != nil {
								return err
							}
							return tx.Set([]byte(key), encoded)
						})
						if e == nil && residentFamilies {
							resident[i].Store(&residentFamily{f, encoded})
						}
						s.mu.Unlock()
						if !errors.Is(e, stale) {
							break
						}
						preparedRetries.Add(1)
					}
				} else {
					s.mu.Lock()
					e = normalUpdate(func(tx *badger.Txn) error {
						key := fmt.Sprintf("trap/family/%d", i)
						var f trap.Family
						if e := read(tx, key, &f); e != nil {
							return e
						}
						f = trap.AdvanceFamily(f, observation, &p).Family
						encoded, e := encodeCompactTrapFamily(f)
						if e != nil {
							return e
						}
						return tx.Set([]byte(key), encoded)
					})
					s.mu.Unlock()
				}
				if e != nil {
					failures <- e
					return
				}
				familyMutations[i].Add(1)
				mutations.Add(1)
			}
		}()
	}
	wake, stopRetirement := make(chan struct{}, 1), make(chan struct{})
	type retireResult struct {
		times []float64
		err   error
	}
	retirementDone := make(chan retireResult, 1)
	var retirement retireResult
	retirementFinished := false
	finishRetirement := func() {
		if native && !retirementFinished {
			retirementFinished = true
			if ownedRetirement {
				for retired.Load() < receiver.Load() {
					if err := normalUpdate(nil); err != nil {
						retirement.err = err
						break
					}
				}
				close(retirementSamples)
				for d := range retirementSamples {
					retirement.times = append(retirement.times, d)
				}
			} else {
				close(stopRetirement)
				retirement = <-retirementDone
			}
		}
	}
	defer finishRetirement()
	if native && !ownedRetirement {
		go func() {
			result := retireResult{}
			for {
				target, after := receiver.Load(), retired.Load()
				if after < target {
					through := min(target, after+128)
					started := time.Now()
					err := s.db.Update(func(tx *badger.Txn) error {
						for seq := after + 1; seq <= through; seq++ {
							if err := tx.Delete([]byte(fmt.Sprintf("repeated/projection/%020d", seq))); err != nil {
								return err
							}
						}
						return write(tx, "repeated/projected", through)
					})
					result.times = append(result.times, float64(time.Since(started).Nanoseconds())/1e6)
					if err != nil {
						result.err = err
						retirementDone <- result
						return
					}
					retired.Store(through)
					continue
				}
				select {
				case <-wake:
				case <-stopRetirement:
					if retired.Load() >= receiver.Load() {
						retirementDone <- result
						return
					}
				}
			}
		}()
	}
	changedProjection := os.Getenv("DELVER_FRONTIERLAB_CHANGED_PROJECTION") == "true"
	projectionLimit := 128
	if value := os.Getenv("DELVER_FRONTIERLAB_PROJECTION_LIMIT"); value != "" {
		projectionLimit, err = strconv.Atoi(value)
		if err != nil || projectionLimit < 1 || projectionLimit > 128 || !native {
			b.Fatal("native projection limit must be 1–128")
		}
	}
	var appliedUpdates []repetition.Update
	phases := map[string][]float64{}
	passes := []float64{}
	type walSample struct {
		Pass               int
		Milliseconds       float64
		Bytes              int64
		CheckpointSequence uint32
	}
	var walTimeline []walSample
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		// Setup is reported separately from projection, never hidden in its timer.
		setupAt := time.Now()
		s.mu.Lock()
		e := normalUpdate(func(tx *badger.Txn) error {
			for _, u := range updates {
				if changedProjection {
					u.Families = append([]repetition.Family(nil), u.Families...)
					for i := range u.Families {
						u.Families[i].Sites += n % 3
					}
					if u.Host != nil {
						h := *u.Host
						h.FamilyObservations += n % 3
						u.Host = &h
					}
				}
				appliedUpdates = append(appliedUpdates, u)
				if e := s.enqueueRepeatedProjection(tx, u); e != nil {
					return e
				}
			}
			return nil
		})
		s.mu.Unlock()
		phases["input_commit"] = append(phases["input_commit"], float64(time.Since(setupAt).Nanoseconds())/1e6)
		if e != nil {
			cancel()
			wg.Wait()
			b.Fatal(e)
		}
		cycleStarted := time.Now()
		for {
			started := time.Now()
			more := false
			if native {
				sourceAfter := receiver.Load()
				sourceThrough := int64(0)
				var page []repetition.Update
				readStarted := time.Now()
				page, sourceThrough, e = s.ReadRepeatedSource(ctx, sourceAfter, projectionLimit)
				more = sourceThrough-sourceAfter == int64(projectionLimit)
				if e == nil && sourceThrough == sourceAfter {
					phases["empty_source_read"] = append(phases["empty_source_read"], float64(time.Since(readStarted).Nanoseconds())/1e6)
					break
				}
				phases["publisher_projection_read"] = append(phases["publisher_projection_read"], float64(time.Since(readStarted).Nanoseconds())/1e6)
				if e == nil && sourceThrough > sourceAfter {
					reportStarted := time.Now()
					var acknowledged int64
					acknowledged, e = writer.ApplyRepeatedSource(ctx, "captured-maintenance-stream", sourceAfter, sourceThrough, page)
					phases["publisher_projection_report"] = append(phases["publisher_projection_report"], float64(time.Since(reportStarted).Nanoseconds())/1e6)
					if e == nil {
						if ownedRetirement {
							retirementQueued.CompareAndSwap(0, time.Now().UnixNano())
						}
						receiver.Store(acknowledged)
						debt := acknowledged - retired.Load()
						for {
							old := retirementPeak.Load()
							if debt <= old || retirementPeak.CompareAndSwap(old, debt) {
								break
							}
						}
						select {
						case wake <- struct{}{}:
						default:
						}
					}
				}
			} else {
				e = s.FlushRepeatedMeasured(ctx, writer, func(name string, d time.Duration) { phases[name] = append(phases[name], float64(d.Nanoseconds())/1e6) })
			}
			durationMs := float64(time.Since(started).Nanoseconds()) / 1e6
			passes = append(passes, durationMs)
			sample := walSample{Pass: n, Milliseconds: durationMs}
			if f, err := os.Open(reportPath + "-wal"); err == nil {
				header := make([]byte, 32)
				if n, _ := f.ReadAt(header, 0); n == 32 {
					sample.CheckpointSequence = binary.BigEndian.Uint32(header[12:16])
				}
				if info, e := f.Stat(); e == nil {
					sample.Bytes = info.Size()
				}
				f.Close()
			}
			sample.Pass = len(passes) - 1
			walTimeline = append(walTimeline, sample)
			if e != nil {
				cancel()
				wg.Wait()
				b.Fatal(e)
			}
			if !more {
				break
			}
		}
		phases["complete_cycle"] = append(phases["complete_cycle"], float64(time.Since(cycleStarted).Nanoseconds())/1e6)
	}
	b.StopTimer()
	cancel()
	wg.Wait()
	select {
	case e := <-failures:
		b.Fatal(e)
	default:
	}
	if native {
		finishRetirement()
		if retirement.err != nil {
			b.Fatal(retirement.err)
		}
		phases["retirement_pass"] = retirement.times
		if retired.Load() != receiver.Load() {
			b.Fatal("retirement debt did not drain")
		}
	}
	// Every prepared commit must preserve the detector's exact state. The
	// observation is fixed per captured family, so replaying committed counts is
	// deterministic even when independent writers finish in different orders.
	for i, original := range families {
		raw, _ := json.Marshal(original)
		var expected trap.Family
		if err = json.Unmarshal(raw, &expected); err != nil {
			b.Fatal(err)
		}
		last := original.Observations[len(original.Observations)-1]
		o := trap.Observation{Site: last.Site, URI: last.URI, Patterns: original.Patterns, Targets: original.URLs, Destinations: original.Destinations, Links: last.Links, CrossSiteLinks: last.CrossSiteLinks}
		for n := int64(0); n < familyMutations[i].Load(); n++ {
			expected = trap.AdvanceFamily(expected, o, &p).Family
		}
		var actual trap.Family
		if err = s.view(func(tx *badger.Txn) error { return read(tx, fmt.Sprintf("trap/family/%d", i), &actual) }); err != nil {
			b.Fatal(err)
		}
		if !reflect.DeepEqual(expected, actual) {
			b.Fatal("captured family state changed", i, familyMutations[i].Load())
		}
	}
	// Check the exact captured family/site rows, not merely the cursor or
	// record count. Titles/bodies are not involved in this metadata projection.
	expected := map[string]string{}
	for _, u := range appliedUpdates {
		for _, f := range u.Families {
			key := "family\x00" + f.ID
			if !f.Confirmed && f.Sites == 0 && f.Representative == "" {
				delete(expected, key)
			} else {
				raw, _ := json.Marshal(f)
				expected[key] = string(raw)
			}
		}
		hosts := append([]repetition.Host(nil), u.Hosts...)
		if u.Host != nil {
			hosts = append(hosts, *u.Host)
		}
		for _, h := range hosts {
			key := h.Host
			if key == "" {
				key = h.Site
			}
			raw, _ := json.Marshal(h)
			expected["host\x00"+key] = string(raw)
		}
	}
	if err = writer.Close(); err != nil {
		b.Fatal(err)
	}
	db, err := sql.Open("sqlite3", reportPath+"?mode=ro")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	actual := map[string]string{}
	for _, q := range []struct{ prefix, query string }{{"family", "SELECT id,payload FROM repeated_families"}, {"host", "SELECT site,payload FROM repeated_sites"}} {
		rows, err := db.Query(q.query)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
			var key, payload string
			if err = rows.Scan(&key, &payload); err != nil {
				rows.Close()
				b.Fatal(err)
			}
			actual[q.prefix+"\x00"+key] = payload
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
	digest := func(data map[string]string) string {
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		h := sha256.New()
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{0})
			h.Write([]byte(data[k]))
			h.Write([]byte{10})
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	expectedHash, actualHash := digest(expected), digest(actual)
	if expectedHash != actualHash {
		b.Fatal("captured report state changed", expectedHash, actualHash)
	}
	phases["complete_pass"] = passes
	summaries := map[string]interface{}{}
	for name, values := range phases {
		sort.Float64s(values)
		sum := 0.0
		for _, v := range values {
			sum += v
		}
		pct := func(p float64) float64 {
			return values[min(len(values)-1, max(0, int(math.Ceil(float64(len(values))*p))-1))]
		}
		summaries[name] = map[string]interface{}{"count": len(values), "mean_ms": sum / float64(len(values)), "p50_ms": pct(.5), "p95_ms": pct(.95), "p99_ms": pct(.99), "max_ms": values[len(values)-1]}
	}
	proof := map[string]interface{}{"scope": "captured projection and concurrent real captured-family mutation; no HTTP; not pipeline acceptance", "cycles": b.N, "passes": len(passes), "projection_limit": projectionLimit, "family_state_parity": true, "prepared_families": preparedFamilies, "resident_families": residentFamilies, "prepared_family_retries": preparedRetries.Load(), "wal_timeline": walTimeline, "changed_projection": changedProjection, "expected_report_hash": expectedHash, "actual_report_hash": actualHash, "projection_rows": len(actual), "receiver_owned_checkpoint": native, "piggyback_retirement": piggyback, "priority_retirement": priorityRetirement, "retirement_peak_sequence_lag": retirementPeak.Load(), "retirement_final_sequence_lag": receiver.Load() - retired.Load(), "families": len(families), "eligible_family_source_records": eligibleFamilyCount, "cohort": "eight largest current-policy eligible family records by encoded bytes", "updates_per_pass": len(updates), "family_mutations": mutations.Load(), "phases": summaries, "samples_ms": phases}
	if path := os.Getenv("DELVER_FRONTIERLAB_MAINTENANCE_RESULT"); path != "" {
		raw, _ := json.MarshalIndent(proof, "", "  ")
		if err = os.WriteFile(path, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
	raw, _ = json.Marshal(summaries)
	b.Log(string(raw))
}
