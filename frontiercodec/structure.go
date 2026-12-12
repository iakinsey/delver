package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/iakinsey/delver/trap"
)

// StructuralCandidates preserves the legacy lookup's band order, lexical
// order and GLOBAL 64-ID limit. Taking 64 independently from each shard and
// scoring their union would change classification when placement changes.
// Returned IDs are hints: the analysis commit must revalidate evidence and
// lookup generations before acknowledging its existing delivery.
func (l *Lab) StructuralCandidates(ctx context.Context, namespace string, signature []uint64) (map[string]bool, error) {
	if namespace != "trap/band/" && namespace != "repeated/band/" {
		return nil, errors.New("unsupported structural namespace")
	}
	out := map[string]bool{}
	prefixes := trap.BandPrefixes(namespace, signature)
	if len(prefixes) == 0 {
		return out, nil
	}
	l.manifestMu.Lock()
	owners := append([]Owner(nil), l.manifest.Owners...)
	l.manifestMu.Unlock()
	// At most 8 shards × 16 bands × 64 compact references; no evidence/window
	// decoding and no URL-history scan occurs during candidate discovery.
	pages := make([][][]Record, len(owners))
	errs := make([]error, len(owners))
	var wait sync.WaitGroup
	for i, owner := range owners {
		wait.Add(1)
		go func(i int, owner Owner) {
			defer wait.Done()
			pages[i] = make([][]Record, len(prefixes))
			errs[i] = l.WithReadView(ctx, owner, func(v Reader) error {
				for band, prefix := range prefixes {
					var err error
					pages[i][band], err = v.Scan(ctx, prefix, nil, 64)
					if err != nil {
						return err
					}
				}
				return nil
			})
		}(i, owner)
	}
	wait.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	for band, prefix := range prefixes {
		var merged []Record
		for shard := range pages {
			merged = append(merged, pages[shard][band]...)
		}
		sort.Slice(merged, func(i, j int) bool { return bytes.Compare(merged[i].Key, merged[j].Key) < 0 })
		for _, record := range merged {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id := string(record.Key[len(prefix):])
			if id == "" {
				return nil, errors.New("empty structural reference")
			}
			out[id] = true
			if len(out) == 64 {
				return out, nil
			}
		}
	}
	return out, nil
}
