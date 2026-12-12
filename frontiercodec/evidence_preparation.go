package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"sort"
	"strings"
)

// evidencePreparation is a private, rebuildable view of one analysis operation.
// It reads committed shard snapshots and collects mutations without holding any
// shard writer lock during detector calculation. Its output is not an ack.
type evidencePreparation struct {
	trapCatalog        *residentTrapOwners
	trapLeases         map[string]*preparedTrapLease
	extraReferences    []string
	lab                *Lab
	manifest           *Manifest
	coordinator        Owner
	views              map[int]ReadView
	owners             map[int]Owner
	familyOwners       map[string]Owner
	reads              map[string]checkedRead
	writes             map[int]map[string]Mutation
	closed             bool
	versionViews       map[string]ReadView
	versionLeases      map[string]*evidenceReadLease
	releaseMaintenance func()
	exactReads         bool
	expectedBytes      int
	metadataIDs        map[string]int64
	eligibilityReads   map[string]eligibilityEntry
	eligibilityUpdates map[string]eligibilityStatus
	minimumSites       int
	planContext        context.Context
}

func (l *Lab) prepareEvidence(coordinator Owner) *evidencePreparation {
	l.manifestMu.Lock()
	m := l.manifestViewLocked()
	l.manifestMu.Unlock()
	return &evidencePreparation{lab: l, manifest: m, coordinator: coordinator, views: map[int]ReadView{}, owners: map[int]Owner{}, familyOwners: map[string]Owner{}, reads: map[string]checkedRead{}, writes: map[int]map[string]Mutation{}, eligibilityReads: map[string]eligibilityEntry{}, eligibilityUpdates: map[string]eligibilityStatus{}}
}
func (p *evidencePreparation) registerFamily(key string) error {
	owner, err := p.manifest.RouteFamily(key)
	if err != nil {
		return err
	}
	p.familyOwners[familyPrefix(key)] = owner
	return nil
}
func (p *evidencePreparation) route(key []byte) (Owner, error) {
	k := string(key)
	if bytes.HasPrefix(key, []byte("allocation/")) {
		if len(key) != len("allocation/")+2 {
			return Owner{}, errors.New("invalid evidence allocation key")
		}
		bucket := binary.BigEndian.Uint16(key[len("allocation/"):])
		if bucket >= VirtualBuckets {
			return Owner{}, errors.New("invalid evidence allocation bucket")
		}
		return p.manifest.Owners[p.manifest.Buckets[bucket]], nil
	}
	if strings.HasPrefix(k, "native/family-retired/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "native/family-retired/"), "/", 2)
		if len(fields) != 2 {
			return Owner{}, errors.New("invalid retired family reference")
		}
		owner, ok := p.familyOwners["family/"+fields[0]+"/"]
		if !ok {
			return Owner{}, errors.New("retired family ownership not registered")
		}
		return owner, nil
	}
	if strings.HasPrefix(k, "native/family-directory/") {
		hash := strings.TrimPrefix(k, "native/family-directory/")
		owner, ok := p.familyOwners["family/"+hash+"/"]
		if !ok {
			return Owner{}, errors.New("family directory ownership not registered")
		}
		return owner, nil
	}
	if strings.HasPrefix(k, "family/") {
		fields := strings.SplitN(k, "/", 3)
		if len(fields) != 3 {
			return Owner{}, errors.New("invalid family part key")
		}
		owner, ok := p.familyOwners[fields[0]+"/"+fields[1]+"/"]
		if !ok {
			return Owner{}, errors.New("family ownership was not registered")
		}
		return owner, nil
	}
	for _, prefix := range []string{"repeated/site/", "native/repeated-host-routing/", "trap/allow/", "trap/blocked/"} {
		if strings.HasPrefix(k, prefix) {
			return p.manifest.RouteCanonicalSite(strings.TrimPrefix(k, prefix))
		}
	}
	if strings.HasPrefix(k, "site_reward/") {
		return p.manifest.RouteCanonicalSite(strings.TrimPrefix(k, "site_reward/"))
	}
	if strings.HasPrefix(k, "hash/") {
		return p.manifest.route("outcome-hash\x00" + strings.TrimPrefix(k, "hash/")), nil
	}
	if strings.HasPrefix(k, "native/outcome-metrics/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "native/outcome-metrics/"), "/", 2)
		if len(fields) != 2 {
			return Owner{}, errors.New("invalid outcome metrics receipt")
		}
		return p.manifest.RouteCanonicalSite(fields[0])
	}
	if strings.HasPrefix(k, "repeated/bucket/") {
		return p.manifest.RouteStructuralBucket(k)
	}
	if strings.HasPrefix(k, "repeated/member/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "repeated/member/"), "/", 2)
		if len(fields) != 2 {
			return Owner{}, errors.New("invalid family member key")
		}
		return p.manifest.RouteFamily("repeated/family/" + fields[0])
	}
	if strings.HasPrefix(k, "repeated/band/") || strings.HasPrefix(k, "trap/band/") {
		at := strings.LastIndexByte(k, '/')
		if at < 0 || at == len(k)-1 {
			return Owner{}, errors.New("invalid structural key")
		}
		if strings.HasPrefix(k, "repeated/band/") {
			return p.manifest.RouteStructuralBucket("repeated/bucket/" + k[at+1:])
		}
		return p.manifest.RouteFamily("trap/family/" + k[at+1:])
	}
	if strings.HasPrefix(k, "trap/gateway-member/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "trap/gateway-member/"), "/", 2)
		if len(fields) != 2 {
			return Owner{}, errors.New("invalid gateway member key")
		}
		return p.manifest.RouteCanonicalSite(fields[0])
	}
	if strings.HasPrefix(k, "trap/evidence-receipt/") {
		fields := strings.SplitN(strings.TrimPrefix(k, "trap/evidence-receipt/"), "/", 2)
		if len(fields) != 2 {
			return Owner{}, errors.New("invalid evidence receipt key")
		}
		return p.manifest.RouteCanonicalSite(fields[0])
	}
	for _, prefix := range []string{"repeated/source/", "repeated/page/", "trap/gateway/", "trap/projection-receipt/"} {
		if strings.HasPrefix(k, prefix) {
			return p.manifest.route("evidence\x00" + k), nil
		}
	}
	// Aggregate counters and outbox sequence are owner-local. Their consumers
	// must merge committed shard projections, not treat one shard as global.
	if ownerLocalEvidenceKey(k) {
		return p.coordinator, nil
	}
	return Owner{}, fmt.Errorf("unsupported evidence namespace")
}
func (p *evidencePreparation) view(ctx context.Context, owner Owner) (ReadView, error) {
	if p.closed {
		return nil, errors.New("evidence preparation closed")
	}
	if v, ok := p.views[owner.Shard]; ok {
		if p.owners[owner.Shard] != owner {
			return nil, ErrStaleOwner
		}
		return v, nil
	}
	if owner.Shard < 0 || owner.Shard >= len(p.lab.shards) {
		return nil, ErrStaleOwner
	}
	s := p.lab.shards[owner.Shard]
	if pinned, ok := p.owners[owner.Shard]; ok {
		if pinned != owner {
			return nil, ErrStaleOwner
		}
	} else {
		if p.versionLeases != nil {
			if err := p.pinVersionOwner(owner); err != nil {
				return nil, err
			}
		} else {
			s.mu.RLock()
			if p.lab.closed.Load() || p.lab.fenced.Load() || s.owner != owner {
				s.mu.RUnlock()
				return nil, ErrStaleOwner
			}
			p.owners[owner.Shard] = owner
		}
	}
	provider, ok := s.engine.(Snapshotter)
	if !ok {
		return nil, errors.New("evidence engine lacks committed views")
	}
	v, err := provider.ReadView(ctx)
	if err != nil {
		return nil, err
	}
	p.views[owner.Shard] = v
	p.owners[owner.Shard] = owner
	return v, nil
}
func (p *evidencePreparation) remember(read checkedRead) error {
	key := fmt.Sprintf("%d:%d:%x:%x", read.Owner.Shard, read.Limit, read.Key, read.After)
	if old, ok := p.reads[key]; ok {
		if old.EligibilityVersion != read.EligibilityVersion {
			return ErrReadChanged
		}
		if old.Missing != read.Missing {
			return ErrReadChanged
		}
		if old.Exact != read.Exact {
			return ErrReadChanged
		}
		if old.Exact {
			if !bytes.Equal(old.Expected, read.Expected) {
				return ErrReadChanged
			}
		} else if old.Digest != read.Digest {
			return ErrReadChanged
		}
		return nil
	}
	if len(p.reads) >= 4096 {
		return errors.New("evidence read-set exceeds bounded operation")
	}
	p.reads[key] = read
	return nil
}
func (p *evidencePreparation) Get(ctx context.Context, key []byte) ([]byte, error) {
	owner, err := p.route(key)
	if err != nil {
		return nil, err
	}
	v, lease, err := p.preparedView(ctx, owner, key)
	if err != nil {
		return nil, err
	}
	raw, err := v.Get(ctx, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	// Immutable family parts are content-addressed. Once this preparation has
	// pinned the family's mutable header, validating that header at commit is
	// sufficient to guard the selected generation. Re-reading and hashing every
	// unchanged observation at commit would scale with its retained window.
	if err == nil && p.lab.concurrentEvidence.Load() && bytes.HasPrefix(key, []byte("family/")) {
		fields := strings.Split(string(key), "/")
		if len(fields) == 4 && fields[2] == "part" && len(fields[1]) == 64 && len(fields[3]) == 64 {
			head := []byte("family/" + fields[1] + "/head")
			identity := fmt.Sprintf("%d:%d:%x:%x", owner.Shard, 0, head, []byte(nil))
			if read, pinned := p.reads[identity]; pinned && !read.Missing {
				if familyHash(raw) != fields[3] {
					return nil, errors.New("family part checksum mismatch")
				}
				return raw, nil
			}
		}
	}
	read := checkedRead{Owner: owner, Key: append([]byte(nil), key...), Missing: errors.Is(err, ErrNotFound), GuardVersion: lease}
	identity := fmt.Sprintf("%d:%d:%x:%x", owner.Shard, 0, key, []byte(nil))
	prior, known := p.reads[identity]
	if lease != nil {
		// The retained logical lease validates the committed generation.
	} else if known && prior.Exact || !known && p.exactReads && len(raw) <= 64<<10 && p.expectedBytes+len(raw) <= 256<<10 {
		// Engine.Get returns owned bytes. Duplicate reads reuse their existing
		// budget and comparison mode even after other keys fill the working set.
		read.Exact = true
		read.Expected = raw
		if !known {
			p.expectedBytes += len(raw)
		}
	} else if !read.Missing {
		sum := sha256.Sum256(raw)
		read.Digest = hex.EncodeToString(sum[:])
	}
	if e := p.remember(read); e != nil {
		return nil, e
	}
	return raw, err
}
func (p *evidencePreparation) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	var owners []Owner
	if bytes.HasPrefix(prefix, []byte("repeated/band/")) || bytes.HasPrefix(prefix, []byte("trap/band/")) {
		owners = p.manifest.Owners
	} else {
		owner, err := p.route(prefix)
		if err != nil {
			return nil, err
		}
		owners = []Owner{owner}
	}
	var rows []Record
	for _, owner := range owners {
		v, lease, err := p.preparedView(ctx, owner, prefix)
		if err != nil {
			return nil, err
		}
		page, err := v.Scan(ctx, prefix, after, limit)
		if err != nil {
			return nil, err
		}
		var digest string
		if lease == nil {
			hash := sha256.New()
			for _, row := range page {
				digestRecord(hash, row)
			}
			digest = hex.EncodeToString(hash.Sum(nil))
		}
		if err = p.remember(checkedRead{Owner: owner, Key: append([]byte(nil), prefix...), After: append([]byte(nil), after...), Limit: limit, Digest: digest, GuardVersion: lease}); err != nil {
			return nil, err
		}
		rows = append(rows, page...)
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
func (p *evidencePreparation) Commit(ctx context.Context, rows []Mutation) error {
	p.planContext = ctx
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.closed {
		return errors.New("evidence preparation closed")
	}
	for _, row := range rows {
		owner, err := p.route(row.Key)
		if err != nil {
			return err
		}
		if p.writes[owner.Shard] == nil {
			p.writes[owner.Shard] = map[string]Mutation{}
		}
		p.writes[owner.Shard][string(row.Key)] = Mutation{Record: Record{append([]byte(nil), row.Key...), append([]byte(nil), row.Value...)}, Delete: row.Delete}
		if len(p.writes[owner.Shard]) > 127 {
			return errors.New("evidence preparation exceeds bounded shard part")
		}
	}
	return nil
}
func (p *evidencePreparation) closeViews() error {
	if p.closed {
		return nil
	}
	p.closed = true
	var errs []error
	for _, v := range p.views {
		errs = append(errs, v.Close())
	}
	for _, v := range p.versionViews {
		errs = append(errs, v.Close())
	}
	for id := range p.owners {
		shard := p.lab.shards[id]
		shard.mu.RUnlock()
		if p.versionLeases != nil {
			shard.releasePreparation()
		}
	}
	if p.releaseMaintenance != nil {
		p.releaseMaintenance()
		p.releaseMaintenance = nil
	}
	return errors.Join(errs...)
}
func (p *evidencePreparation) Close() error {
	p.finishTrapLeases(false)
	err := p.closeViews()
	for _, lease := range p.versionLeases {
		lease.release(p.lab)
	}
	return err
}
func (p *evidencePreparation) plan(id string, refs []string) (checkedOperation, error) {
	refs = append(append([]string(nil), refs...), p.extraReferences...)
	// Stable host membership need not take a write fence when only its retained
	// observation window changed. Keep a read dependency for commit validation.
	if p.lab.concurrentEvidence.Load() {
		ctx := p.planContext
		if ctx == nil {
			ctx = context.Background()
		}
		for _, writes := range p.writes {
			for key, row := range writes {
				if row.Delete || !strings.HasPrefix(key, "native/repeated-host-routing/") {
					continue
				}
				previous, err := p.Get(ctx, row.Key)
				if err == nil && bytes.Equal(previous, row.Value) {
					delete(writes, key)
				} else if err != nil && !errors.Is(err, ErrNotFound) {
					p.Close()
					return checkedOperation{}, err
				}
			}
		}
	}
	// Release pinned views before acquiring commit locks. Re-entering a read
	// lock while shard movement waits would deadlock; epoch/read validation
	// detects any movement or writes after this boundary.
	if err := p.closeViews(); err != nil {
		return checkedOperation{}, err
	}
	op := checkedOperation{ID: id, Refs: append([]string(nil), refs...), Coordinator: p.coordinator, EligibilityUpdates: p.eligibilityUpdates}
	for shard, writes := range p.writes {
		part := ShardOperation{Owner: p.manifest.Owners[shard]}
		for _, row := range writes {
			part.Mutations = append(part.Mutations, row)
		}
		sort.Slice(part.Mutations, func(i, j int) bool { return bytes.Compare(part.Mutations[i].Key, part.Mutations[j].Key) < 0 })
		op.Parts = append(op.Parts, part)
	}
	sort.Slice(op.Parts, func(i, j int) bool { return op.Parts[i].Owner.Shard < op.Parts[j].Owner.Shard })
	for _, read := range p.reads {
		op.Reads = append(op.Reads, read)
	}
	// Use the same reference collector as owner-local compact preparation.
	refsCollector := newEvidenceReferences(refs)
	for _, part := range op.Parts {
		for _, row := range part.Mutations {
			if err := refsCollector.visit(row); err != nil {
				return checkedOperation{}, err
			}
		}
	}
	op.Refs = refsCollector.sorted()

	return op, nil
}

// transaction binds effects to this operation's existing owners. Source IDs
// lease the same durable, non-overlapping virtual-bucket ranges as URL IDs;
// an aborted preparation consumes no range and cannot collide with the URL
// interner's already committed in-memory leases.
func (p *evidencePreparation) transaction(ctx context.Context, operation, epoch string) *evidenceTransaction {
	tx := newEvidenceTransaction(ctx, p, operation)
	tx.frames = p.manifest.RepeatedFrames
	ranges := map[uint16]IDRange{}
	tx.allocate = func(uri, site string) (int64, error) {
		if p.lab.concurrentEvidence.Load() {
			canonical, err := frontier.Normalize(uri, "")
			if err != nil {
				return 0, err
			}
			id, ok := p.metadataIDs[canonical]
			if !ok || id <= 0 {
				return 0, errors.New("evidence source identity was not prepared before ownership")
			}
			return id, nil
		}
		bucket, err := p.manifest.CanonicalSiteBucket(site)
		if err != nil {
			return 0, err
		}
		r := ranges[bucket]
		if id, ok := r.Take(); ok {
			ranges[bucket] = r
			return int64(id), nil
		}
		key := append([]byte("allocation/"), byte(bucket>>8), byte(bucket))
		raw, err := tx.buffer.Get(ctx, key)
		var counter uint64
		if err == nil {
			if len(raw) != 8 {
				return 0, errors.New("invalid source allocation checkpoint")
			}
			counter = binary.BigEndian.Uint64(raw)
		} else if !errors.Is(err, ErrNotFound) {
			return 0, err
		}
		r, err = bucketIDRange(p.manifest.AllocationBase, bucket, counter)
		if err != nil {
			return 0, err
		}
		if err = tx.buffer.Commit(ctx, []Mutation{{Record: Record{key, number(counter + 1)}}}); err != nil {
			return 0, err
		}
		id, _ := r.Take()
		ranges[bucket] = r
		return int64(id), nil
	}
	tx.routing = func() error { return tx.Increment("native/evidence-routing", 1) }
	tx.project = func(u repetition.Update) error {
		var sequence uint64
		if err := tx.Read("native/evidence-outbox-sequence", &sequence); err != nil && err != frontier.ErrEvidenceMissing {
			return err
		}
		if sequence == ^uint64(0) {
			return errors.New("evidence outbox sequence exhausted")
		}
		sequence++
		if err := tx.Write("native/evidence-outbox-sequence", sequence); err != nil {
			return err
		}
		u.Epoch = epoch
		u.Revision = 0
		// The retained projector assigns a durable global report revision while
		// merging outboxes. Per-shard source revisions must not masquerade as a
		// single monotonic global revision and skip another owner's updates.
		return tx.Write(fmt.Sprintf("native/evidence-outbox/%020d", sequence), u)
	}
	return tx
}
