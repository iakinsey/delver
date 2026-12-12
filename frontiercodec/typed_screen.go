package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/iakinsey/delver/protection"
)

type TypedScreenSample struct {
	Model        string  `json:"model"`
	Pair         int     `json:"pair"`
	Records      int     `json:"records"`
	Transactions int     `json:"transactions"`
	Seconds      float64 `json:"seconds"`
	P50MS        float64 `json:"p50_ms"`
	P95MS        float64 `json:"p95_ms"`
	P99MS        float64 `json:"p99_ms"`
	MaxMS        float64 `json:"max_ms"`
}

// ScreenTypedCapturedOperations compares small critical-operation prototypes.
// It neither fetches captured URLs nor claims end-to-end crawler throughput.
// Source engines open read-only; the target root must not already exist.
func ScreenTypedCapturedOperations(ctx context.Context, source, output string, policy *protection.Policy, expectedPolicy string, iterations int, emit func(TypedScreenSample) error) (err error) {
	if policy == nil || policy.DestinationDigest() != expectedPolicy || iterations < 1 || iterations > 1000 {
		return errors.New("current protection policy and bounded screen required")
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return err
	}
	if source == output {
		return errors.New("source and target must differ")
	}
	if err = os.Mkdir(output, 0700); err != nil {
		return err
	}
	capture, err := openLab(source, true)
	if err != nil {
		return err
	}
	defer capture.Close()
	manifest := capture.manifest
	groups := make([][]CandidateRecord, len(manifest.Owners))
	for i, owner := range manifest.Owners {
		err = capture.WithReadView(ctx, owner, func(reader Reader) error {
			var after []byte
			for len(groups[i]) < 16 {
				batch, e := reader.Scan(ctx, []byte("native/active/"), after, 128)
				if e != nil {
					return e
				}
				if len(batch) == 0 {
					break
				}
				for _, entry := range batch {
					after = entry.Key
					var h Head
					if e = json.Unmarshal(entry.Value, &h); e != nil {
						return e
					}
					row, e := LoadPending(ctx, reader, h.ID)
					if e != nil {
						return e
					}
					record, e := CandidateFromPending(row)
					if e != nil {
						return e
					}
					refs := []string{record.Candidate.Request.URI, record.Candidate.Request.Origin, record.Candidate.Request.ScopeRoot}
					if e = policy.GuardMany(refs, func() error { return nil }); errors.Is(e, protection.ErrBlocked) {
						continue
					} else if e != nil {
						return e
					}
					groups[i] = append(groups[i], record)
					if len(groups[i]) == 16 {
						break
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(groups[i]) == 0 {
			return errors.New("protected capture has no active cohort for an owner")
		}
	}
	if err = capture.Close(); err != nil {
		return err
	}
	for pair := 0; pair < 5; pair++ {
		models := []string{"badger-json", "sqlite-typed"}
		if pair%2 == 1 {
			models[0], models[1] = models[1], models[0]
		}
		for _, model := range models {
			if err = ctx.Err(); err != nil {
				return err
			}
			sample := TypedScreenSample{Model: model, Pair: pair}
			err = func() (err error) {
				m := manifest
				m.Engine = "badger"
				if model == "sqlite-typed" {
					m.Engine = "sqlite"
				}
				m.DetectorFormat = 0
				root := filepath.Join(output, fmt.Sprintf("pair-%d-%s", pair, model))
				store, err := Create(root, m)
				if err != nil {
					return err
				}
				defer store.Close()
				versions := make([]int64, len(groups))
				digests := make([][]string, len(groups))
				apply := func(shard, step int, initial bool) error {
					records := groups[shard]
					refs := make([]string, 0, len(records)*3)
					typed := make([]TypedCandidateChange, len(records))
					kv := make([]CandidateChange, len(records))
					for j, record := range records {
						if !initial {
							record.Candidate.LastFailure = []string{"connection", "timeout"}[step%2]
						}
						before := "missing"
						version := int64(-1)
						if !initial {
							before = digests[shard][j]
							version = versions[shard]
						}
						kv[j] = CandidateChange{Before: before, After: record}
						typed[j] = TypedCandidateChange{BeforeVersion: version, After: record}
						refs = append(refs, record.Candidate.Request.URI, record.Candidate.Request.Origin, record.Candidate.Request.ScopeRoot)
					}
					operation := fmt.Sprintf("screen/%d/%d/%t", shard, step, initial)
					if model == "sqlite-typed" {
						err = store.WithOwner(m.Owners[shard], func(engine Engine) error {
							_, e := engine.(*SQLite).ApplyTypedCandidates(ctx, operation, typed, policy.GuardMany)
							return e
						})
					} else {
						_, err = store.ApplyCandidateBatch(ctx, m.Owners[shard], operation, kv, func(commit func() error) error { return policy.GuardMany(refs, commit) })
					}
					if err != nil {
						return err
					}
					// Both models include caller-side predecessor-token preparation in timing.
					// The typed model uses a stable committed version, rather than JSON hashes.
					if model == "badger-json" {
						for j, change := range kv {
							digests[shard][j], err = CandidateDigest(change.After)
							if err != nil {
								return err
							}
						}
					}
					if !initial {
						versions[shard]++
					}
					return nil
				}
				for i, records := range groups {
					digests[i] = make([]string, len(records))
					if err = apply(i, 0, true); err != nil {
						return err
					}
					sample.Records += len(records)
				}
				var durations []float64
				started := time.Now()
				for step := 0; step < iterations; step++ {
					for i := range groups {
						t := time.Now()
						if err = apply(i, step, false); err != nil {
							return err
						}
						durations = append(durations, float64(time.Since(t))/float64(time.Millisecond))
						sample.Transactions++
					}
				}
				sample.Seconds = time.Since(started).Seconds()
				sort.Float64s(durations)
				percentile := func(p float64) float64 { return durations[int(float64(len(durations)-1)*p)] }
				sample.P50MS = percentile(.5)
				sample.P95MS = percentile(.95)
				sample.P99MS = percentile(.99)
				sample.MaxMS = durations[len(durations)-1]
				// Complete record equality and counts after the final durable boundary.
				for i, records := range groups {
					err = store.WithOwner(m.Owners[i], func(engine Engine) error {
						for _, want := range records {
							want.Candidate.LastFailure = []string{"connection", "timeout"}[(iterations-1)%2]
							var got CandidateRecord
							if model == "sqlite-typed" {
								got, _, err = engine.(*SQLite).LoadTypedCandidate(ctx, want.ID)
							} else {
								var row Pending
								row, err = (HotCold{engine}).Load(ctx, want.ID)
								if err == nil {
									got, err = CandidateFromPending(row)
								}
							}
							if err != nil {
								return err
							}
							if !reflect.DeepEqual(got, want) {
								return fmt.Errorf("critical-operation final record mismatch: id=%d", want.ID)
							}
						}
						var counts NativeCounts
						if model == "sqlite-typed" {
							counts, err = readTypedCounts(ctx, engine.(*SQLite).db)
						} else {
							counts, err = readNativeCounts(ctx, engine)
						}
						if err != nil {
							return err
						}
						if counts.Retained != int64(len(records)) {
							return errors.New("critical-operation count mismatch")
						}
						return nil
					})
					if err != nil {
						return err
					}
				}
				return nil
			}()
			if err != nil {
				return err
			}
			if policy.DestinationDigest() != expectedPolicy {
				return errors.New("protection changed during screen")
			}
			if err = emit(sample); err != nil {
				return err
			}
		}
	}
	return nil
}
