package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

const dispatchedReadyKey = "native/dispatched-ready"
const dispatchedPrefix = "native/dispatched/"

func dispatchedIndexKey(uri string) []byte {
	h := sha256.Sum256([]byte(uri))
	return append([]byte(dispatchedPrefix), h[:]...)
}
func isDispatched(r *CandidateRecord) bool {
	return r != nil && r.Candidate.State == "dispatched" && r.Candidate.Terminal == 0
}

// Only outstanding deliveries occupy this hot namespace. Hash collisions retain
// distinct stable IDs and are resolved against full authoritative URL identities.
func updateDispatchedIndex(ctx context.Context, b *bufferedEngine, before, after *CandidateRecord) error {
	if isDispatched(before) && isDispatched(after) && before.ID == after.ID && before.Candidate.Request.URI == after.Candidate.Request.URI {
		return nil
	}
	change := func(r *CandidateRecord, add bool) error {
		key := dispatchedIndexKey(r.Candidate.Request.URI)
		var ids []int64
		raw, err := b.Get(ctx, key)
		if err == nil {
			if err = json.Unmarshal(raw, &ids); err != nil {
				return err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		found := false
		kept := ids[:0]
		for _, id := range ids {
			if id == r.ID {
				found = true
				if !add {
					continue
				}
			}
			kept = append(kept, id)
		}
		if add && !found {
			kept = append(kept, r.ID)
		}
		if len(kept) == 0 {
			return b.Commit(ctx, []Mutation{{Record: Record{Key: key}, Delete: true}})
		}
		raw, err = json.Marshal(kept)
		if err != nil {
			return err
		}
		return b.Commit(ctx, []Mutation{{Record: Record{key, raw}}})
	}
	if isDispatched(before) {
		if err := change(before, false); err != nil {
			return err
		}
	}
	if isDispatched(after) {
		return change(after, true)
	}
	return nil
}

// PrepareCapturedDispatchedIndex upgrades an exclusively owned prototype using
// its captured unfinished-delivery inventory. The authoritative dispatched count
// must equal the verified, unique inventory on every shard before any write.
// This avoids rescanning retained history merely to build a small derived index.
// Ordinary production migration builds this index with primary import instead.
func (l *Lab) PrepareCapturedDispatchedIndex(ctx context.Context, requests []message.FetcherRequest) error {
	if len(requests) > 1024 {
		return errors.New("captured delivery inventory exceeds bound")
	}
	l.manifestMu.Lock()
	owners := append([]Owner(nil), l.manifest.Owners...)
	l.manifestMu.Unlock()
	groups := make([][]message.FetcherRequest, len(owners))
	seen := map[string]bool{}
	for _, request := range requests {
		uri, err := frontiermodel.Normalize(request.URI, "")
		if err != nil || uri != request.URI || seen[uri] {
			return errors.New("invalid or duplicate captured delivery")
		}
		seen[uri] = true
		owner, err := l.routeCapturedSite(site.Key(uri))
		if err != nil {
			return err
		}
		groups[owner.Shard] = append(groups[owner.Shard], request)
	}
	prepared := make([][]CandidateRecord, len(owners))
	for _, owner := range owners {
		if err := l.WithOwner(owner, func(e Engine) error {
			counts, err := readNativeCounts(ctx, e)
			if err != nil {
				return err
			}
			if counts.Dispatched != int64(len(groups[owner.Shard])) {
				return errors.New("captured delivery inventory differs from authoritative count")
			}
			for _, request := range groups[owner.Shard] {
				id, _, err := lookupIdentity(ctx, e, request.URI)
				if err != nil {
					return err
				}
				if id == 0 {
					return errors.New("captured delivery identity missing")
				}
				row, err := LoadPending(ctx, e, id)
				if err != nil {
					return err
				}
				record, err := CandidateFromPending(row)
				if err != nil {
					return err
				}
				if !isDispatched(&record) || record.Candidate.Request.FrontierGeneration != request.FrontierGeneration {
					return errors.New("captured delivery generation or state changed")
				}
				prepared[owner.Shard] = append(prepared[owner.Shard], record)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, owner := range owners {
		if err := l.WithOwner(owner, func(e Engine) error {
			if raw, err := e.Get(ctx, []byte(dispatchedReadyKey)); err == nil {
				if !bytes.Equal(raw, []byte("1")) {
					return errors.New("unsupported dispatched directory")
				}
				return nil
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			for start := 0; start < len(prepared[owner.Shard]); start += 128 {
				b := newBufferedEngine(e)
				for _, record := range prepared[owner.Shard][start:min(start+128, len(prepared[owner.Shard]))] {
					if err := updateDispatchedIndex(ctx, b, nil, &record); err != nil {
						return err
					}
				}
				if err := b.Flush(ctx); err != nil {
					return err
				}
			}
			return e.Commit(ctx, []Mutation{{Record: Record{[]byte(dispatchedReadyKey), []byte("1")}}})
		}); err != nil {
			return err
		}
	}
	return nil
}
