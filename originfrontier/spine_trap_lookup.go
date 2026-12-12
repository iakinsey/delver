package originfrontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/trap"
)

type TrapOwnerMatch struct {
	FamilyID   string
	Candidates int
	Limited    bool
}

// A bounded distributed read of structural bands, not a frontier-wide writer.
// The budget is global across physical owners, and all views are immutable.
func (q *PagedQueue) MatchTrapOwner(ctx context.Context, o trap.Observation, settings trap.Settings) (TrapOwnerMatch, error) {
	var result TrapOwnerMatch
	if err := settings.Validate(); err != nil {
		return result, err
	}
	if !settings.Enabled {
		return result, nil
	}
	if len(o.Signature) != 64 {
		return result, errors.New("trap signature required")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return result, err
	}
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_trap_lookup", time.Since(at))
		}
	}()
	type pinned struct {
		reader  spineEvidenceReader
		release func()
	}
	views := make([]pinned, 0, len(sources))
	defer func() {
		for _, view := range views {
			view.release()
		}
	}()
	for _, source := range sources {
		v, err := source.Store.acquireSpineView(true)
		if err != nil {
			return result, err
		}
		views = append(views, pinned{reader: spineEvidenceReader{store: source.Store, view: v}, release: v.reader.release})
	}
	owners := map[string]int{}
	for _, prefix := range trap.BandPrefixes("trap/band/", o.Signature) {
		for node, view := range views {
			rows, err := view.reader.Scan(ctx, prefix, nil, 128)
			if err != nil {
				return result, err
			}
			for _, row := range rows {
				if !bytes.HasPrefix(row.Key, prefix) || !bytes.Equal(row.Value, []byte("true")) {
					return result, errors.New("invalid trap lookup entry")
				}
				id := string(row.Key[len(prefix):])
				raw, err := hex.DecodeString(id)
				if err != nil || len(raw) != 12 || int(q.options.Layout.Owners[TrapFamilyBucket(id)]) != node {
					return result, ErrFenced
				}
				if _, known := owners[id]; !known {
					if len(owners) == 128 {
						return TrapOwnerMatch{Candidates: 128, Limited: true}, nil
					}
					owners[id] = node
				}
			}
			if len(rows) == 128 {
				return TrapOwnerMatch{Candidates: len(owners), Limited: true}, nil
			}
		}
	}
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result.Candidates = len(ids)
	best := uint64(0)
	for _, id := range ids {
		candidate, err := codec.ReadTrapOwnerSummary(ctx, views[owners[id]].reader, id)
		if errors.Is(err, codec.ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		similarity := trap.Similarity(candidate.Signature, o.Signature)
		if similarity >= settings.Similarity && (candidate.Observations > best || candidate.Observations == best && (result.FamilyID == "" || id < result.FamilyID)) {
			result.FamilyID = id
			best = candidate.Observations
		}
	}
	return result, ctx.Err()
}
