package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

type familyCleanup struct {
	Key, After string
	Generation string `json:",omitempty"`
	RetainHead bool   `json:",omitempty"` // Sanitized trap checkpoint remains authoritative during retirement.
	Signature  []uint64
	Phase      int
}
type evidenceReaderEngine struct{ Reader }

func (e evidenceReaderEngine) Commit(context.Context, []Mutation) error {
	return errors.New("read-only evidence snapshot")
}
func (e evidenceReaderEngine) Close() error { return nil }
func familyGuard(owner Owner, key string) checkedOperation {
	rows := []Mutation{{Record: Record{Key: []byte(familyPrefix(key) + "head")}}}
	if strings.HasPrefix(key, "repeated/family/") {
		rows = append(rows, Mutation{Record: Record{Key: eligibilityGuard(strings.TrimPrefix(key, "repeated/family/"))}})
	}
	return checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: rows}}}
}

func (l *Lab) purgeFamilyJob(ctx context.Context, owner Owner, jobKey []byte, job familyCleanup) error {
	unlock := l.lockScopedEvidence(familyGuard(owner, job.Key))
	defer unlock()
	return l.purgeFamilyJobLocked(ctx, owner, jobKey)
}

// Keep only this family's logical guard across passes. Physical transactions
// remove at most 127 records plus a cursor. Other families keep progressing.
func (l *Lab) purgeFamilyJobLocked(ctx context.Context, owner Owner, jobKey []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pass CompactFamilyRemovalPass
		err := l.withPhysicalOwner(owner, func(e Engine) error {
			var err error
			pass, err = PrepareCompactFamilyRemovalPass(ctx, e, jobKey)
			if err != nil {
				return err
			}
			if len(pass.Mutations) == 0 {
				return nil
			}
			return e.Commit(ctx, pass.Mutations)
		})
		if err != nil {
			return err
		}
		protection.CleanupScanned(ctx, int64(pass.Scanned))
		if pass.Complete {
			return nil
		}
	}
}

func (l *Lab) retiredFamilyMatches(ctx context.Context, owner Owner, key string, match func(string) bool) (found, matched bool, signature []uint64, err error) {
	var after []byte
	for {
		var rows []Record
		err = l.WithReadView(ctx, owner, func(r Reader) error {
			var e error
			rows, e = r.Scan(ctx, familyRetiredPrefix(key), after, 128)
			return e
		})
		if err != nil {
			return
		}
		for _, row := range rows {
			found = true
			var refs retiredFamilyReferences
			if err = json.Unmarshal(row.Value, &refs); err != nil {
				return
			}
			if len(refs.Signature) > 0 {
				signature = refs.Signature
			}
			var changed bool
			_, changed, err = protection.SanitizeJSON(row.Value, match)
			if err != nil {
				return
			}
			matched = matched || changed
			protection.CleanupScanned(ctx, 1)
		}
		if len(rows) < 128 {
			return
		}
		after = append(after[:0], rows[len(rows)-1].Key...)
	}
}

// PurgeDetectorFamilies includes active and retired evidence, detached parts,
// receipts and unfinished preparations. Durable targets precede deletion. This
// primitive does not claim queue or workspace-wide cleanup completion.
func (l *Lab) PurgeDetectorFamilies(ctx context.Context, match func(string) bool) error {
	if match == nil {
		return errors.New("family purge requires destination matcher")
	}
	l.manifestMu.Lock()
	owners := append([]Owner(nil), l.manifest.Owners...)
	l.manifestMu.Unlock()
	for _, owner := range owners {
		for {
			var rows []Record
			if err := l.WithReadView(ctx, owner, func(r Reader) error {
				var err error
				rows, err = r.Scan(ctx, []byte("native/family-cleanup/"), nil, 1)
				return err
			}); err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			var job familyCleanup
			if err := json.Unmarshal(rows[0].Value, &job); err != nil {
				return err
			}
			if !evidenceFamily(job.Key) {
				return errors.New("invalid cleanup target")
			}
			if err := l.purgeFamilyJob(ctx, owner, rows[0].Key, job); err != nil {
				return err
			}
		}
		var after []byte
		for {
			var directories []Record
			if err := l.WithReadView(ctx, owner, func(r Reader) error {
				var err error
				directories, err = r.Scan(ctx, []byte("native/family-directory/"), after, 128)
				return err
			}); err != nil {
				return err
			}
			for _, directory := range directories {
				if err := ctx.Err(); err != nil {
					return err
				}
				var key string
				if err := json.Unmarshal(directory.Value, &key); err != nil {
					return err
				}
				if !evidenceFamily(key) || !bytes.Equal(directory.Key, familyDirectoryKey(key)) {
					return errors.New("invalid family directory")
				}
				if err := l.drainFamilyGarbage(ctx, owner, key); err != nil {
					return err
				}

				var raw []byte
				var digest string
				err := l.WithReadView(ctx, owner, func(r Reader) error {
					var e error
					raw, digest, e = (FamilyParts{evidenceReaderEngine{r}}).Load(ctx, key)
					return e
				})
				missing := errors.Is(err, ErrNotFound)
				if err != nil && !missing {
					return err
				}
				changed := false
				var clean []byte
				if !missing {
					clean, changed, err = protection.SanitizeJSON(raw, match)
					if err != nil {
						return err
					}
				}
				retired, retiredMatch, signature, err := l.retiredFamilyMatches(ctx, owner, key, match)
				if err != nil {
					return err
				}
				changed = changed || retiredMatch
				protection.CleanupScanned(ctx, 1)
				if missing && !retired {
					var parts []Record
					if err = l.WithReadView(ctx, owner, func(r Reader) error {
						var e error
						parts, e = r.Scan(ctx, []byte(familyPrefix(key)+"part/"), nil, 1)
						return e
					}); err != nil {
						return err
					}
					if len(parts) > 0 {
						return errors.New("orphaned family parts lack attributable metadata")
					}
				}
				if !changed {
					continue
				}
				if !missing && !retiredMatch && strings.HasPrefix(key, "trap/family/") {
					var remaining trap.Family
					if clean != nil {
						if err = json.Unmarshal(clean, &remaining); err != nil {
							return err
						}
					}
					if len(remaining.Observations) > 0 {
						if err := l.requireSanitizedTrapCleanup(ctx); err != nil {
							return err
						}
						unlock := l.lockScopedEvidence(familyGuard(owner, key))
						unlockRouting := l.lockEvidenceKeys(checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: []Mutation{{Record: Record{Key: []byte("native/evidence-routing")}}}}}})
						var target CompactFamilyRemovalTarget
						err = l.withPhysicalOwner(owner, func(e Engine) error {
							var err error
							target, err = PrepareCompactTrapSanitization(ctx, e, key, digest, match)
							if err != nil || len(target.Mutations) == 0 {
								return err
							}
							return e.Commit(ctx, target.Mutations)
						})
						unlockRouting()
						if err == nil && len(target.JobKey) > 0 {
							err = l.purgeFamilyJobLocked(ctx, owner, target.JobKey)
						}
						l.clearEligibility()
						unlock()
						if err != nil {
							return err
						}
						continue
					}
				}
				job := familyCleanup{Key: key, Signature: signature}
				if !missing && strings.HasPrefix(key, "trap/family/") {
					var family trap.Family
					if err = json.Unmarshal(raw, &family); err != nil {
						return err
					}
					job.Signature = family.Signature
				}
				// Range locks cover only the initial reference invalidation, not physical
				// deletion. Match readers for unrelated families can proceed afterward.
				var bands []Mutation
				if strings.HasPrefix(key, "trap/family/") {
					id := strings.TrimPrefix(key, "trap/family/")
					for _, band := range trap.BandPrefixes("trap/band/", job.Signature) {
						bands = append(bands, Mutation{Record: Record{Key: append(band, []byte(id)...)}, Delete: true})
					}
				}
				releaseMaintenance := l.shareEvidenceMaintenance()
				unlockBands := l.lockEvidenceKeys(checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: bands}}})
				unlockFamily := l.lockEvidenceKeys(familyGuard(owner, key))
				unlockRouting := l.lockEvidenceKeys(checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: []Mutation{{Record: Record{Key: []byte("native/evidence-routing")}}}}}})
				jobKey := []byte("native/family-cleanup/" + familyHash([]byte(key)))
				err = l.withPhysicalOwner(owner, func(e Engine) error {
					h, e2 := (FamilyParts{e}).header(ctx, familyPrefix(key))
					if missing {
						if !errors.Is(e2, ErrNotFound) {
							if e2 != nil {
								return e2
							}
							return ErrReadChanged
						}
					} else {
						if e2 != nil {
							return e2
						}
						if h.Digest != digest {
							return ErrReadChanged
						}
					}
					target, e2 := PrepareCompactFamilyRemovalTarget(ctx, e, key, digest, job.Signature)
					if e2 != nil {
						return e2
					}
					if len(target.Mutations) == 0 {
						return nil
					}
					return e.Commit(ctx, target.Mutations)

				})
				unlockBands()
				unlockRouting()
				if err == nil {
					err = l.purgeFamilyJobLocked(ctx, owner, jobKey)
				}
				l.clearEligibility()
				unlockFamily()
				releaseMaintenance()
				if err != nil {
					return err
				}
			}
			if len(directories) < 128 {
				break
			}
			after = append(after[:0], directories[len(directories)-1].Key...)
		}
	}
	return nil
}

// Retire tracked superseded and interrupted preparation parts in bounded passes.
// Release physical and logical ownership between passes so other work proceeds.
func (l *Lab) drainFamilyGarbage(ctx context.Context, owner Owner, key string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		visited := 0
		pending := false
		unlock := l.lockScopedEvidence(familyGuard(owner, key))
		err := l.withPhysicalOwner(owner, func(e Engine) error {
			jobs, err := e.Scan(ctx, []byte(familyPrefix(key)+"gc/"), nil, 1)
			if err != nil || len(jobs) == 0 {
				return err
			}
			pending = true
			visited, err = (FamilyParts{e}).Collect(ctx, key)
			return err
		})
		unlock()
		if err != nil {
			return err
		}
		if !pending {
			return nil
		}
		protection.CleanupScanned(ctx, int64(visited))
	}
}
