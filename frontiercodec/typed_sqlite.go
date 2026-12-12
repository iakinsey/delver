package frontiercodec

// This is a critical-operation prototype, not a registered crawler resource.
// URL state uses typed columns, stable versions and binary provenance. The
// existing normalized origin indexes keep each candidate URI once and batch
// head updates. Scope/reference strings retain their current round-trip form.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/iakinsey/delver/types"
)

type TypedCandidateChange struct {
	BeforeVersion int64           `json:"before_version"` // -1 requires a new identity
	After         CandidateRecord `json:"after"`
}

var errTypedReplay = errors.New("typed candidate operation already committed")

func (s *SQLite) PrepareTypedCandidates(ctx context.Context) error {
	if s.typedCandidatesReady.Load() {
		return nil
	}
	if err := s.PrepareNormalized(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS typed_candidates(
 id INTEGER PRIMARY KEY,version INTEGER NOT NULL,repeated INTEGER NOT NULL,pinned INTEGER NOT NULL,
 provenance BLOB,exclusion_policy TEXT NOT NULL,next_attempt INTEGER NOT NULL,last_failure TEXT NOT NULL,
 discovered INTEGER NOT NULL,state TEXT NOT NULL,sequence INTEGER NOT NULL,terminal INTEGER NOT NULL,
	 attempt INTEGER NOT NULL,queued_at INTEGER NOT NULL,scope_root TEXT NOT NULL,generation TEXT NOT NULL,
	 request_id TEXT NOT NULL,host TEXT NOT NULL,protocol TEXT NOT NULL,hops INTEGER NOT NULL,depth INTEGER NOT NULL,trap_excluded INTEGER NOT NULL,source_origin TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS typed_receipts(id TEXT PRIMARY KEY,digest BLOB NOT NULL) WITHOUT ROWID;
 CREATE TABLE IF NOT EXISTS typed_counts(id INTEGER PRIMARY KEY CHECK(id=1),retained INTEGER NOT NULL,active INTEGER NOT NULL,pending INTEGER NOT NULL,reserved INTEGER NOT NULL,dispatched INTEGER NOT NULL,retry_wait INTEGER NOT NULL,parked INTEGER NOT NULL,terminal INTEGER NOT NULL,max_sequence INTEGER NOT NULL);
 INSERT OR IGNORE INTO typed_counts VALUES(1,0,0,0,0,0,0,0,0,0);
 CREATE TABLE IF NOT EXISTS typed_site_counts(site TEXT PRIMARY KEY,active INTEGER NOT NULL CHECK(active>=0)) WITHOUT ROWID;
 CREATE INDEX IF NOT EXISTS typed_active ON typed_candidates(sequence,id) WHERE terminal=0 AND state IN ('pending','reserved');
 CREATE INDEX IF NOT EXISTS typed_dispatched ON typed_candidates(sequence,id) WHERE terminal=0 AND state='dispatched';`)
	if err == nil {
		s.typedCandidatesReady.Store(true)
	}
	return err
}
func encodeProvenance(ids []int64) []byte {
	if ids == nil {
		return nil
	}
	raw := make([]byte, len(ids)*8)
	for i, id := range ids {
		binary.BigEndian.PutUint64(raw[i*8:], uint64(id))
	}
	return raw
}
func decodeProvenance(raw []byte) ([]int64, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw)%8 != 0 {
		return nil, errors.New("invalid provenance vector")
	}
	ids := make([]int64, len(raw)/8)
	for i := range ids {
		ids[i] = int64(binary.BigEndian.Uint64(raw[i*8:]))
	}
	return ids, nil
}

// ApplyTypedCandidates keeps FULL synchronous SQLite transactions. One durable
// batch owns URL rows, heads and replay receipts. No worker or queue API changes.
func (s *SQLite) ApplyTypedCandidates(ctx context.Context, operation string, changes []TypedCandidateChange, fence func([]string, func() error) error) (replayed bool, err error) {
	if operation == "" || len(operation) > 512 || len(changes) == 0 || len(changes) > 128 || fence == nil {
		return false, errors.New("bounded typed operation and protection fence required")
	}
	if err = s.PrepareTypedCandidates(ctx); err != nil {
		return false, err
	}
	rows := make([]Pending, len(changes))
	refs := make([]string, 0, len(changes)*3)
	seen := map[int64]bool{}
	for i, change := range changes {
		if change.BeforeVersion < -1 || seen[change.After.ID] {
			return false, errors.New("invalid typed version or duplicate URL identity")
		}
		seen[change.After.ID] = true
		rows[i], err = candidateMetadata(change.After)
		if err != nil {
			return false, err
		}
		refs = append(refs, change.After.Candidate.Request.URI, change.After.Candidate.Request.Origin, change.After.Candidate.Request.ScopeRoot)
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256(raw)
	err = fence(refs, func() error {
		return s.applyNormalized(ctx, rows, func(tx *sql.Tx) error {
			var previous []byte
			e := tx.QueryRowContext(ctx, "SELECT digest FROM typed_receipts WHERE id=?", operation).Scan(&previous)
			if e == nil {
				if !bytes.Equal(previous, digest[:]) {
					return errors.New("typed delivery replay changed payload")
				}
				return errTypedReplay
			}
			if e != sql.ErrNoRows {
				return e
			}
			statement, e := tx.PrepareContext(ctx, `INSERT INTO typed_candidates VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
   ON CONFLICT(id) DO UPDATE SET version=excluded.version,repeated=excluded.repeated,pinned=excluded.pinned,provenance=excluded.provenance,
   exclusion_policy=excluded.exclusion_policy,next_attempt=excluded.next_attempt,last_failure=excluded.last_failure,
   discovered=excluded.discovered,state=excluded.state,sequence=excluded.sequence,terminal=excluded.terminal,
   attempt=excluded.attempt,queued_at=excluded.queued_at,scope_root=excluded.scope_root,generation=excluded.generation,
	   request_id=excluded.request_id,host=excluded.host,protocol=excluded.protocol,hops=excluded.hops,depth=excluded.depth,trap_excluded=excluded.trap_excluded,source_origin=excluded.source_origin`)
			if e != nil {
				return e
			}
			defer statement.Close()
			counts, e := readTypedCounts(ctx, tx)
			if e != nil {
				return e
			}
			siteDeltas := map[string]int64{}
			for i, change := range changes {
				var version int64
				var oldState string
				var oldTerminal, oldSequence int64
				e = tx.QueryRowContext(ctx, "SELECT version,state,terminal,sequence FROM typed_candidates WHERE id=?", change.After.ID).Scan(&version, &oldState, &oldTerminal, &oldSequence)
				if e == sql.ErrNoRows {
					version = -1
				} else if e != nil {
					return e
				}
				if version != change.BeforeVersion {
					return ErrReadChanged
				}
				if version == math.MaxInt64 {
					return errors.New("typed URL version exhausted")
				}
				next := version + 1
				c := change.After.Candidate
				active := counts.Active
				if version >= 0 {
					if e = counts.addState(oldState, oldTerminal, oldSequence, -1); e != nil {
						return e
					}
				}
				if e = counts.addState(c.State, c.Terminal, c.Sequence, 1); e != nil {
					return e
				}
				siteDeltas[rows[i].Site] += counts.Active - active
				r := c.Request
				_, e = statement.ExecContext(ctx, change.After.ID, next, c.Repeated, c.NormalPinned, encodeProvenance(c.Origins), c.ExclusionPolicy, c.NextAttempt, c.LastFailure, c.Discovered, c.State, c.Sequence, c.Terminal, r.Attempt, r.QueuedAt, r.ScopeRoot, string(r.FrontierGeneration), string(r.RequestID), r.Host, string(r.Protocol), r.Hops, r.Depth, change.After.TrapExcluded, r.Origin)
				if e != nil {
					return e
				}
			}
			for site, delta := range siteDeltas {
				if delta == 0 {
					continue
				}
				var existing int64
				e = tx.QueryRowContext(ctx, "SELECT active FROM typed_site_counts WHERE site=?", site).Scan(&existing)
				if e != nil && e != sql.ErrNoRows {
					return e
				}
				if existing+delta < 0 {
					return errors.New("typed site count underflow")
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO typed_site_counts VALUES(?,?) ON CONFLICT(site) DO UPDATE SET active=excluded.active`, site, existing+delta); e != nil {
					return e
				}
			}
			if _, e = tx.ExecContext(ctx, `UPDATE typed_counts SET retained=?,active=?,pending=?,reserved=?,dispatched=?,retry_wait=?,parked=?,terminal=?,max_sequence=? WHERE id=1`, counts.Retained, counts.Active, counts.Pending, counts.Reserved, counts.Dispatched, counts.RetryWait, counts.Parked, counts.Terminal, counts.MaxSequence); e != nil {
				return e
			}
			_, e = tx.ExecContext(ctx, "INSERT INTO typed_receipts VALUES(?,?)", operation, digest[:])
			return e
		})
	})
	if errors.Is(err, errTypedReplay) {
		return true, nil
	}
	return false, err
}

type typedCountReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readTypedCounts(ctx context.Context, reader typedCountReader) (counts NativeCounts, err error) {
	counts.Version = nativeCounterFormat
	err = reader.QueryRowContext(ctx, `SELECT retained,active,pending,reserved,dispatched,retry_wait,parked,terminal,max_sequence FROM typed_counts WHERE id=1`).Scan(&counts.Retained, &counts.Active, &counts.Pending, &counts.Reserved, &counts.Dispatched, &counts.RetryWait, &counts.Parked, &counts.Terminal, &counts.MaxSequence)
	return
}

func (s *SQLite) LoadTypedCandidate(ctx context.Context, id int64) (record CandidateRecord, version int64, err error) {
	if err = s.PrepareTypedCandidates(ctx); err != nil {
		return
	}
	c := &record.Candidate
	r := &c.Request
	var provenance []byte
	var generation, requestID, protocol string
	err = s.db.QueryRowContext(ctx, `SELECT t.id,t.version,u.uri,t.repeated,t.pinned,t.provenance,t.exclusion_policy,t.next_attempt,t.last_failure,t.discovered,t.state,t.sequence,t.terminal,
	 t.attempt,t.queued_at,t.scope_root,t.generation,t.request_id,t.host,t.protocol,t.hops,t.depth,t.trap_excluded,t.source_origin
	 FROM typed_candidates t JOIN urls u ON u.id=t.id WHERE t.id=?`, id).Scan(&record.ID, &version, &r.URI, &c.Repeated, &c.NormalPinned, &provenance, &c.ExclusionPolicy, &c.NextAttempt, &c.LastFailure, &c.Discovered, &c.State, &c.Sequence, &c.Terminal, &r.Attempt, &r.QueuedAt, &r.ScopeRoot, &generation, &requestID, &r.Host, &protocol, &r.Hops, &r.Depth, &record.TrapExcluded, &r.Origin)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	if err != nil {
		return
	}
	c.Origins, err = decodeProvenance(provenance)
	if err != nil {
		return record, version, fmt.Errorf("URL%d: %w", id, err)
	}
	r.FrontierGeneration = types.UUID(generation)
	r.RequestID = types.UUID(requestID)
	r.Protocol = types.Protocol(protocol)
	return
}
