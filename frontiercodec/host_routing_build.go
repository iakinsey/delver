package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

type hostRoutingBuild struct {
	Source, Policy, Epoch, After string
	Records                      int64
	Complete                     bool
}

const hostRoutingBuildKey = "native/host-routing-build"

// RebuildHostRouting is an offline, bounded, restartable projection over site
// windows. It does not inspect retained URL history or fetch destinations.
// Each batch verifies its projection before advancing its durable seek cursor.
func (l *Lab) RebuildHostRouting(ctx context.Context, analyzer frontier.EvidenceAnalyzer, policy *protection.Policy, progress func(int64)) error {
	if policy == nil || l.workerStarted.Load() {
		return errors.New("host routing rebuild requires offline ownership and current protection")
	}
	if err := analyzer.Repeated.Validate(); err != nil {
		return err
	}
	digest := policy.DestinationDigest()
	l.manifestMu.Lock()
	m := l.manifest
	l.manifestMu.Unlock()
	var total int64
	for _, owner := range m.Owners {
		state := hostRoutingBuild{Source: m.SourceSHA256, Policy: digest, Epoch: analyzer.Epoch}
		err := l.WithReadView(ctx, owner, func(r Reader) error {
			raw, e := r.Get(ctx, []byte(hostRoutingBuildKey))
			if errors.Is(e, ErrNotFound) {
				return nil
			}
			if e != nil {
				return e
			}
			return json.Unmarshal(raw, &state)
		})
		if err != nil {
			return err
		}
		if state.Source != m.SourceSHA256 || state.Policy != digest || state.Epoch != analyzer.Epoch {
			return errors.New("host routing rebuild source, policy or settings changed")
		}
		for !state.Complete {
			if err := ctx.Err(); err != nil {
				return err
			}
			if policy.DestinationDigest() != digest {
				return protection.ErrChanged
			}
			var rows []Record
			if err = l.WithReadView(ctx, owner, func(r Reader) error {
				var e error
				rows, e = r.Scan(ctx, []byte("repeated/site/"), []byte(state.After), 127)
				return e
			}); err != nil {
				return err
			}
			changes := make([]Mutation, 0, len(rows)+1)
			refs := []string{}
			for _, row := range rows {
				canonical := strings.TrimPrefix(string(row.Key), "repeated/site/")
				expected, e := m.RouteCanonicalSite(canonical)
				if e != nil {
					return e
				}
				if expected != owner {
					return errors.New("site evidence is stored under another owner")
				}
				if e = frontier.ValidateReplayDetectorRecord(string(row.Key), row.Value); e != nil {
					return e
				}
				var site repetition.SiteState
				if e = json.Unmarshal(row.Value, &site); e != nil {
					return e
				}
				routing := frontier.BuildHostRouting(site.Window, canonical, site.Epoch, analyzer.Repeated)
				raw, e := json.Marshal(routing)
				if e != nil {
					return e
				}
				changes = append(changes, Mutation{Record: Record{[]byte("native/repeated-host-routing/" + canonical), raw}})
				r, e := evidenceRecordReferences(frontier.ReplayDetectorRecord{Key: string(row.Key), Value: row.Value})
				if e != nil {
					return e
				}
				refs = append(refs, r...)
			}
			next := state
			if len(rows) > 0 {
				next.After = string(rows[len(rows)-1].Key)
				next.Records += int64(len(rows))
			}
			next.Complete = len(rows) < 127
			raw, e := json.Marshal(next)
			if e != nil {
				return e
			}
			changes = append(changes, Mutation{Record: Record{[]byte(hostRoutingBuildKey), raw}})
			err = policy.GuardMany(refs, func() error {
				return l.WithOwner(owner, func(engine Engine) error {
					if e := engine.Commit(ctx, changes); e != nil {
						return e
					}
					for _, change := range changes {
						actual, e := engine.Get(ctx, change.Key)
						if e != nil {
							return e
						}
						if !bytes.Equal(actual, change.Value) {
							return errors.New("host routing projection verification failed")
						}
					}
					return nil
				})
			})
			if err != nil {
				return err
			}
			state = next
			if progress != nil {
				progress(total + state.Records)
			}
		}
		total += state.Records
		if progress != nil {
			progress(total)
		}
	}
	// Publication is version-fenced: old native writers cannot leave an
	// authoritative projection stale because their manifest decoder rejects 2.
	return policy.GuardDestinationDigest(digest, func() error {
		l.manifestMu.Lock()
		defer l.manifestMu.Unlock()
		next := l.manifest
		next.DetectorFormat = 2
		if err := WriteManifest(l.root, next); err != nil {
			l.fenced.Store(true)
			return err
		}
		l.setManifestLocked(next)
		return nil
	})
}
