package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"path/filepath"
)

type TransferProof struct {
	Records int64  `json:"records"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
}

func digestRecord(h hash.Hash, r Record) {
	var size [8]byte
	for _, field := range [][]byte{r.Key, r.Value} {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write(field)
	}
}

// Walk uses bounded reads; the caller must hold ownership stable for the walk.
func Walk(ctx context.Context, e Engine, visit func([]Record) error) (TransferProof, error) {
	if streaming, ok := e.(interface {
		WalkSnapshot(context.Context, func([]Record) error) (TransferProof, error)
	}); ok {
		return streaming.WalkSnapshot(ctx, visit)
	}
	var proof TransferProof
	h := sha256.New()
	var after []byte
	for {
		rows, err := e.Scan(ctx, nil, after, 128)
		if err != nil {
			return proof, err
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			digestRecord(h, r)
			proof.Records++
			proof.Bytes += int64(len(r.Key) + len(r.Value))
		}
		if visit != nil {
			if err := visit(rows); err != nil {
				return proof, err
			}
		}
		after = append(after[:0], rows[len(rows)-1].Key...)
	}
	proof.SHA256 = hex.EncodeToString(h.Sum(nil))
	return proof, nil
}

func openEngine(kind, path string, budget int64) (Engine, error) {
	switch kind {
	case "badger":
		return OpenBadger(path, budget)
	case "pebble":
		return OpenPebble(path, budget)
	case "sqlite":
		return OpenSQLite(path, budget)
	default:
		return nil, errors.New("unsupported engine")
	}
}

// MoveShard copies one fenced physical shard, verifies its logical contents,
// then atomically publishes a new ownership epoch. Other shards keep committing.
// Before the manifest commit, the original is authoritative; an interrupted
// copy is an unreferenced experiment directory, never a second active owner.
func (l *Lab) MoveShard(ctx context.Context, owner Owner) (Owner, TransferProof, error) {
	if l.memoryOnlyDiagnostic.Load() {
		return Owner{}, TransferProof{}, errors.New("memory-only diagnostic cannot publish shard movement")
	}
	if owner.Shard < 0 || owner.Shard >= len(l.shards) {
		return Owner{}, TransferProof{}, ErrStaleOwner
	}
	s := l.shards[owner.Shard]
	s.retire.Lock()
	defer s.retire.Unlock()
	releasePreparation, err := s.drainPreparations(ctx)
	if err != nil {
		return Owner{}, TransferProof{}, err
	}
	defer releasePreparation()
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.closed.Load() || l.fenced.Load() || s.owner != owner {
		return Owner{}, TransferProof{}, ErrStaleOwner
	}
	if owner.Epoch == ^uint64(0) {
		return Owner{}, TransferProof{}, errors.New("owner epoch exhausted")
	}
	source := s.engine
	observer, observed := source.(*measuredWorkerEngine)
	if observed {
		source = observer.Engine
	}
	if sqlite, ok := source.(*SQLite); ok {
		var tables int
		if err := sqlite.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'records'").Scan(&tables); err != nil {
			return Owner{}, TransferProof{}, err
		}
		if tables != 0 {
			return Owner{}, TransferProof{}, errors.New("normalized SQLite movement requires full-table export; KV transfer refused")
		}
	}
	next := Owner{Shard: owner.Shard, Epoch: owner.Epoch + 1, Directory: fmt.Sprintf("shard-%02d-epoch-%d", owner.Shard, owner.Epoch+1)}
	path := filepath.Join(l.root, next.Directory)
	// Existing destinations may be interrupted copies. Never reuse them silently.
	if err := makeDestination(path); err != nil {
		return Owner{}, TransferProof{}, err
	}
	l.manifestMu.Lock()
	kind, budget := l.manifest.Engine, (l.manifest.BudgetBytes-l.cacheReserveBytes)/int64(len(l.shards))
	l.manifestMu.Unlock()
	dest, err := openEngine(kind, path, budget)
	if err != nil {
		return Owner{}, TransferProof{}, err
	}
	activated := false
	defer func() {
		if !activated {
			dest.Close()
		}
	}()
	proof, err := Walk(ctx, source, func(rows []Record) error {
		mutations := make([]Mutation, len(rows))
		for i, r := range rows {
			mutations[i] = Mutation{Record: r}
		}
		return dest.Commit(ctx, mutations)
	})
	if err != nil {
		return Owner{}, proof, err
	}
	check, err := Walk(ctx, dest, nil)
	if err != nil {
		return Owner{}, proof, err
	}
	if check != proof {
		return Owner{}, proof, errors.New("shard transfer verification failed")
	}
	if err := ctx.Err(); err != nil {
		return Owner{}, proof, err
	}
	l.manifestMu.Lock()
	manifest := l.manifest
	manifest.Owners = append([]Owner(nil), manifest.Owners...)
	manifest.Owners[owner.Shard] = next
	err = WriteManifest(l.root, manifest)
	// A failure after rename can make publication ambiguous. Reject every further
	// write until reopen reads the authoritative manifest; never keep a stale owner.
	if err != nil {
		l.fenced.Store(true)
	}
	var retired Engine
	if err == nil {
		l.setManifestLocked(manifest)
		s.owner = next
		retired = s.engine
		s.engine = dest
		if observed {
			// Ownership changes replace the database handle, not the existing
			// runtime instrumentation. Do not silently stop measuring syncs.
			s.engine = &measuredWorkerEngine{Engine: dest, controller: observer.controller}
		}
		activated = true
	}
	l.manifestMu.Unlock()
	// Only the moved shard remains fenced while its retired handle closes.
	// Slow synchronous flushing must not hold the global ownership manifest.
	if retired != nil {
		err = retired.Close()
	}
	return next, proof, err
}
