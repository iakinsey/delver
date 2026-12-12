package originfrontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

type RepeatedOwnerMatch struct {
	FamilyID   string
	Candidates int
	Limited    bool
}

type repeatedOwnerPrototype struct {
	id      string
	profile repetition.Profile
}

// MatchRepeatedOwner reads bounded immutable per-shard views. The candidate
// budget is global, never multiplied by shard count. No family owner is held
// while another shard is read, and no retained URL history is visited.
func (q *PagedQueue) MatchRepeatedOwner(ctx context.Context, p repetition.Profile, settings repetition.Settings) (RepeatedOwnerMatch, error) {
	return q.matchRepeatedOwner(ctx, p, settings, nil)
}

func (q *PagedQueue) matchRepeatedOwner(ctx context.Context, p repetition.Profile, settings repetition.Settings, memo *repeatedReconcileMemo) (RepeatedOwnerMatch, error) {
	if err := settings.Validate(); err != nil {
		return RepeatedOwnerMatch{}, err
	}
	if settings.Mode == "off" {
		return RepeatedOwnerMatch{}, nil
	}
	if len(p.Structure) != 64 || len(p.Text) == 0 || len(p.Text) > 128 || len(p.Destinations) == 0 || len(p.Destinations) > settings.MaxDestinations {
		return RepeatedOwnerMatch{}, errors.New("eligible structural profile required")
	}
	if q.ReadyQueue == nil {
		return RepeatedOwnerMatch{}, errors.New("native family ownership required")
	}
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_family_lookup", time.Since(at))
		}
	}()
	if memo != nil {
		if err := memo.fence(); err != nil {
			return RepeatedOwnerMatch{}, err
		}
		if memo.ready && slices.Equal(p.Structure, memo.structure) {
			q.repeatedLookupReuses.Add(1)
			return matchRepeatedPrototypes(ctx, p, settings, memo.candidates)
		}
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return RepeatedOwnerMatch{}, err
	}
	type pinned struct {
		reader  spineEvidenceReader
		release func()
	}
	views := make([]pinned, 0, len(sources))
	defer func() {
		for _, v := range views {
			v.release()
		}
	}()
	for _, source := range sources {
		v, err := source.Store.acquireSpineView(true)
		if err != nil {
			return RepeatedOwnerMatch{}, err
		}
		views = append(views, pinned{reader: spineEvidenceReader{store: source.Store, view: v}, release: v.reader.release})
	}
	owners := map[string]int{}
	for _, prefix := range trap.BandPrefixes("native/repeated-event-band/", p.Structure) {
		for node, v := range views {
			rows, err := v.reader.Scan(ctx, prefix, nil, 128)
			if err != nil {
				return RepeatedOwnerMatch{}, err
			}
			for _, row := range rows {
				if !bytes.HasPrefix(row.Key, prefix) || !bytes.Equal(row.Value, []byte("true")) {
					return RepeatedOwnerMatch{}, errors.New("invalid repeated owner lookup entry")
				}
				id := string(row.Key[len(prefix):])
				decoded, decodeErr := hex.DecodeString(id)
				if decodeErr != nil || len(decoded) != 32 || int(q.options.Layout.Owners[RepeatedFamilyBucket(id)]) != node {
					return RepeatedOwnerMatch{}, ErrFenced
				}
				if _, known := owners[id]; !known {
					if len(owners) == 128 {
						return RepeatedOwnerMatch{Candidates: 128, Limited: true}, nil
					}
					owners[id] = node
				}
			}
			if len(rows) == 128 {
				return RepeatedOwnerMatch{Candidates: len(owners), Limited: true}, nil
			}
		}
	}
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	prototypes := make([]repeatedOwnerPrototype, 0, len(ids))
	// Stable minimum among independently qualifying prototypes prevents concurrent
	// first proposals from permanently preferring their own exact fingerprint.
	for _, id := range ids {
		node := owners[id]
		candidate, err := codec.ReadRepeatedOwnerCandidate(ctx, views[node].reader, id)
		if errors.Is(err, codec.ErrNotFound) {
			continue
		}
		if err != nil {
			return RepeatedOwnerMatch{}, err
		}
		allowed := true
		for _, uri := range []string{candidate.Prototype.URI, candidate.Prototype.RequestedURI} {
			if uri != "" {
				if err := sources[node].Store.policy.Check(uri); errors.Is(err, protection.ErrBlocked) {
					allowed = false
					break
				} else if err != nil {
					return RepeatedOwnerMatch{}, err
				}
			}
		}
		if !allowed {
			continue
		}
		prototypes = append(prototypes, repeatedOwnerPrototype{id, candidate.Prototype})
	}
	if memo != nil {
		memo.structure = append([]uint64(nil), p.Structure...)
		memo.candidates = prototypes
		memo.ready = true
	}
	return matchRepeatedPrototypes(ctx, p, settings, prototypes)
}

func matchRepeatedPrototypes(ctx context.Context, p repetition.Profile, settings repetition.Settings, prototypes []repeatedOwnerPrototype) (RepeatedOwnerMatch, error) {
	result := RepeatedOwnerMatch{Candidates: len(prototypes)}
	for _, candidate := range prototypes {
		measurement := repetition.Compare(p, candidate.profile)
		if measurement.Qualifies(settings) && (result.FamilyID == "" || candidate.id < result.FamilyID) {
			result.FamilyID = candidate.id
		}
	}

	return result, ctx.Err()
}
