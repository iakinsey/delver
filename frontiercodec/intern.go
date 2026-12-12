package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"sync"

	"github.com/iakinsey/delver/site"
)

// IdentityRef is metadata only. Imported IDs must come from the verified owner
// export; zero asks the owning bucket for a new durable ID. Reference identities
// do not admit URLs or create pending work. This is not a worker acknowledgment.
type IdentityRef struct {
	ID     int64  `json:"id"`
	URI    string `json:"uri"`
	Origin string `json:"origin"`
	Site   string `json:"site"`
}

func validateIdentityRef(ref IdentityRef) error {
	u, err := url.Parse(ref.URI)
	if err != nil || u.User != nil || u.Host == "" || u.Path == "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || u.String() != ref.URI || ref.ID < 0 || ref.Origin != u.Scheme+"://"+u.Host || ref.Site != site.Key(ref.URI) {
		return errors.New("invalid canonical identity reference")
	}
	return nil
}

func exactKey(uri string) []byte {
	sum := sha256.Sum256([]byte(uri))
	return append([]byte("exact/"), sum[:]...)
}

// A hash hit is never proof of URL equality, including collision buckets.
func lookupIdentity(ctx context.Context, e Reader, uri string) (int64, []int64, error) {
	ref, ids, err := lookupCanonicalIdentity(ctx, e, uri)
	return ref.ID, ids, err
}

// Resolve the collision bucket and the matching immutable record in one pass.
// Hash equality alone never identifies a URL. Returning the already verified
// description avoids reopening the same cold record solely to check ownership.
func lookupCanonicalIdentity(ctx context.Context, e Reader, uri string) (IdentityRef, []int64, error) {
	raw, err := e.Get(ctx, exactKey(uri))
	if errors.Is(err, ErrNotFound) {
		return IdentityRef{}, nil, nil
	}
	if err != nil {
		return IdentityRef{}, nil, err
	}
	var ids []int64
	if err = json.Unmarshal(raw, &ids); err != nil {
		return IdentityRef{}, nil, err
	}
	var found IdentityRef
	for _, id := range ids {
		if id <= 0 {
			return IdentityRef{}, nil, errors.New("invalid exact URL identity")
		}
		raw, err := e.Get(ctx, identity("url/", id))
		if err != nil {
			return IdentityRef{}, nil, err
		}
		var fixed coldIdentity
		if err = json.Unmarshal(raw, &fixed); err != nil {
			return IdentityRef{}, nil, err
		}
		if fixed.URI == uri {
			if found.ID != 0 && found.ID != id {
				return IdentityRef{}, nil, errors.New("canonical URL has multiple identities")
			}
			found = IdentityRef{ID: id, URI: fixed.URI, Origin: fixed.Origin, Site: fixed.Site}
		}
	}
	return found, ids, nil
}

// reserveInternRanges runs under one physical shard's writer ownership. Several
// cold buckets obtain their ranges in ONE sync rather than one sync per new
// origin. The cache is bounded by virtual buckets, never discovered URL count.
func (l *Lab) reserveInternRanges(ctx context.Context, owner Owner, e Engine, needed map[uint16]int) error {
	s := l.shards[owner.Shard]
	if s.idRanges == nil {
		s.idRanges = map[uint16]IDRange{}
	}
	allocated := map[uint16]IDRange{}
	var changes []Mutation
	for bucket, count := range needed {
		r := s.idRanges[bucket]
		if r.End >= r.Next && r.End-r.Next >= uint64(count) {
			continue
		}
		key := append([]byte("allocation/"), byte(bucket>>8), byte(bucket))
		raw, err := e.Get(ctx, key)
		var counter uint64
		if err == nil {
			if len(raw) != 8 {
				return errors.New("invalid ID allocation checkpoint")
			}
			counter = binary.BigEndian.Uint64(raw)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		l.manifestMu.Lock()
		base := l.manifest.AllocationBase
		l.manifestMu.Unlock()
		rangeValue, err := bucketIDRange(base, bucket, counter)
		if err != nil {
			return err
		}
		allocated[bucket] = rangeValue
		changes = append(changes, Mutation{Record: Record{key, number(counter + 1)}})
	}
	if len(changes) > 0 {
		sort.Slice(changes, func(i, j int) bool { return bytes.Compare(changes[i].Key, changes[j].Key) < 0 })
		if err := e.Commit(ctx, changes); err != nil {
			return err
		}
		for bucket, r := range allocated {
			s.idRanges[bucket] = r
		}
	}
	return nil
}

func (l *Lab) internPart(ctx context.Context, m Manifest, owner Owner, e Engine, refs []IdentityRef) ([]IdentityRef, error) {
	if len(refs) > 64 {
		return nil, errors.New("identity part exceeds 128 stored records")
	}
	if s, ok := e.(*SQLite); ok {
		return l.internNormalizedPart(ctx, m, owner, s, refs)
	}
	if m.Engine == "sqlite" {
		return nil, errors.New("normalized SQLite identity adapter required")
	}
	resolved := append([]IdentityRef(nil), refs...)
	needed := map[uint16]int{}
	oldBuckets := map[string][]int64{}
	newRows := make([]bool, len(refs))
	for i, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fixed, ids, err := lookupCanonicalIdentity(ctx, e, ref.URI)
		found := fixed.ID
		if err != nil {
			return nil, err
		}
		oldBuckets[string(exactKey(ref.URI))] = ids
		if found > 0 {
			if ref.ID > 0 && ref.ID != found {
				return nil, errors.New("replay changed stable URL identity")
			}

			if fixed.Origin != ref.Origin || fixed.Site != ref.Site {
				return nil, errors.New("canonical URL ownership changed")
			}
			resolved[i].ID = found
			continue
		}
		if ref.ID > 0 && uint64(ref.ID) >= m.AllocationBase {
			return nil, errors.New("unknown imported ID overlaps native allocation ranges")
		}
		newRows[i] = true
		if ref.ID == 0 {
			bucket, _ := m.CanonicalSiteBucket(ref.Site)
			needed[bucket]++
		}
	}
	if err := l.reserveInternRanges(ctx, owner, e, needed); err != nil {
		return nil, err
	}
	changes := map[string]Mutation{}
	for i, ref := range resolved {
		if !newRows[i] {
			continue
		}
		if ref.ID == 0 {
			bucket, _ := m.CanonicalSiteBucket(ref.Site)
			r := l.shards[owner.Shard].idRanges[bucket]
			id, ok := r.Take()
			if !ok {
				return nil, errors.New("reserved identity range unavailable")
			}
			l.shards[owner.Shard].idRanges[bucket] = r
			ref.ID = int64(id)
			resolved[i].ID = ref.ID
		}
		key := identity("url/", ref.ID)
		var fixed coldIdentity
		raw, err := e.Get(ctx, key)
		if previous, ok := changes[string(key)]; ok {
			raw = previous.Value
			err = nil
		}
		if err == nil {
			if err = json.Unmarshal(raw, &fixed); err != nil {
				return nil, err
			}
			if fixed.URI != ref.URI || fixed.Origin != ref.Origin || fixed.Site != ref.Site {
				return nil, errors.New("stable ID reassigned")
			}
		} else if errors.Is(err, ErrNotFound) {
			raw, err = json.Marshal(coldIdentity{URI: ref.URI, Origin: ref.Origin, Site: ref.Site, ReferenceOnly: true})
			if err != nil {
				return nil, err
			}
			changes[string(key)] = Mutation{Record: Record{key, raw}}
		} else {
			return nil, err
		}
		lookup := exactKey(ref.URI)
		ids := oldBuckets[string(lookup)]
		present := false
		for _, id := range ids {
			present = present || id == ref.ID
		}
		if !present {
			ids = append(ids, ref.ID)
			oldBuckets[string(lookup)] = ids
		}
		raw, err = json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		changes[string(lookup)] = Mutation{Record: Record{lookup, raw}}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		rows := make([]Mutation, 0, len(changes))
		for _, v := range changes {
			rows = append(rows, v)
		}
		sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
		if err := e.Commit(ctx, rows); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// InternReferences commits independent shards concurrently. Partial committed
// identities remain harmless and replayable if another shard fails: the caller
// must retain its existing upstream delivery until staging itself commits.
// No frontier-wide writer mutex or per-URL global allocation write is used.
func (l *Lab) InternReferences(ctx context.Context, refs []IdentityRef) ([]IdentityRef, error) {
	if len(refs) > 128 {
		return nil, errors.New("identity preparation exceeds 128 references")
	}
	l.manifestMu.Lock()
	m := l.manifest
	m.Owners = append([]Owner(nil), m.Owners...)
	l.manifestMu.Unlock()
	preferred := map[string]IdentityRef{}
	var order []string
	ids := map[int64]string{}
	for _, ref := range refs {
		if err := validateIdentityRef(ref); err != nil {
			return nil, err
		}
		if ref.ID > 0 {
			if other, ok := ids[ref.ID]; ok && other != ref.URI {
				return nil, errors.New("duplicate captured URL ID")
			}
			ids[ref.ID] = ref.URI
		}
		old, exists := preferred[ref.URI]
		if !exists {
			order = append(order, ref.URI)
		} else {
			if old.Origin != ref.Origin || old.Site != ref.Site || old.ID > 0 && ref.ID > 0 && old.ID != ref.ID {
				return nil, errors.New("conflicting captured URL identities")
			}
			if old.ID > 0 {
				ref.ID = old.ID
			}
		}
		preferred[ref.URI] = ref
	}
	groups := make([][]IdentityRef, len(m.Owners))
	for _, uri := range order {
		ref := preferred[uri]
		owner, err := m.RouteCanonicalSite(ref.Site)
		if err != nil {
			return nil, err
		}
		groups[owner.Shard] = append(groups[owner.Shard], ref)
	}
	type outcome struct {
		rows []IdentityRef
		err  error
	}
	completed := make(chan outcome, len(groups))
	var wait sync.WaitGroup
	for shard, group := range groups {
		if len(group) == 0 {
			continue
		}
		wait.Add(1)
		go func(owner Owner, group []IdentityRef) {
			defer wait.Done()
			// Prepared references already have durable identities. Verify them
			// in a committed read view without waiting behind an unrelated
			// writer's fsync. Missing or new identities retain writer ownership,
			// transactional allocation and the unchanged synchronous path.
			var done []IdentityRef
			if m.Engine != "sqlite" {
				known, missing, err := l.partitionReferences(ctx, owner, group)
				if err != nil {
					completed <- outcome{nil, err}
					return
				}
				done = known
				group = missing
				if len(group) == 0 {
					completed <- outcome{done, nil}
					return
				}
			}
			err := l.WithURLMutation(owner, func(e Engine) error {
				for len(group) > 0 {
					n := min(64, len(group))
					rows, err := l.internPart(ctx, m, owner, e, group[:n])
					if err != nil {
						return err
					}
					done = append(done, rows...)
					group = group[n:]
				}
				return nil
			})
			completed <- outcome{done, err}
		}(m.Owners[shard], group)
	}
	wait.Wait()
	close(completed)
	resolved := map[string]IdentityRef{}
	var failures []error
	for result := range completed {
		for _, ref := range result.rows {
			resolved[ref.URI] = ref
		}
		if result.err != nil {
			failures = append(failures, result.err)
		}
	}
	out := make([]IdentityRef, len(refs))
	for i, ref := range refs {
		if r, ok := resolved[ref.URI]; ok {
			out[i] = r
		}
	}
	if len(failures) > 0 {
		return out, fmt.Errorf("identity preparation incomplete: %w", errors.Join(failures...))
	}
	return out, nil
}

// One committed read partitions known and missing references. New references do
// not force all already durable identities back through a shard writer.
func (l *Lab) partitionReferences(ctx context.Context, owner Owner, refs []IdentityRef) (known, missing []IdentityRef, err error) {
	err = l.WithReadView(ctx, owner, func(r Reader) error {
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			fixed, _, err := lookupCanonicalIdentity(ctx, r, ref.URI)
			if err != nil {
				return err
			}
			if fixed.ID == 0 {
				missing = append(missing, ref)
				continue
			}
			if ref.ID > 0 && fixed.ID != ref.ID {
				return errors.New("replay changed stable URL identity")
			}
			if fixed.Origin != ref.Origin || fixed.Site != ref.Site {
				return errors.New("canonical URL ownership changed")
			}
			known = append(known, fixed)
		}
		return nil
	})
	return
}
