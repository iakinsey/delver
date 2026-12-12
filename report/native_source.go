package report

// Native report rows and their receiving watermarks share one FULL transaction.
// This is bounded projection into the existing ledger, not another queue.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"runtime/trace"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

// URLTransition references the existing edge/visited arrays. It adds no
// second copy of a URI to the durable projection input.
type URLTransition struct {
	Index   uint16 `json:"i"`
	Known   bool   `json:"k,omitempty"`
	Visited bool   `json:"v,omitempty"`
}

type URLRemoval struct {
	Host           int64
	HostDigest     [32]byte
	Known, Visited int64
}
type SourceReport struct {
	Traps       []TrapUpdate    `json:",omitempty"`
	URLRemovals []URLRemoval    `json:",omitempty"`
	AccountURLs bool            `json:",omitempty"`
	URLChanges  []URLTransition `json:",omitempty"`
	Sequence    int64
	Edges       []URL
	Visited     []string
	Record      *SavedRecord
	Repeated    []repetition.Update `json:",omitempty"`
}

// SourceReportRows is the shared bound for projection readers and the receiver.
func SourceReportRows(u SourceReport) int {
	n := len(u.Edges) + len(u.Visited) + len(u.URLRemovals) + len(u.Traps)
	if u.Record != nil {
		n++
	}
	for _, change := range u.Repeated {
		n += len(change.Families) + len(change.Hosts)
		if change.Host != nil {
			n++
		}
	}
	return n
}

type SourceReportBatch struct {
	Source         string
	After, Through int64
	Updates        []SourceReport
}

// Metadata projections use the existing progress ledger, independently of the
// repeated-family revision ledger and its legacy-writer fence.
func (s *Store) ReportSourceCheckpoint(ctx context.Context, source string) (int64, error) {
	if !validRepeatedSource(source) {
		return 0, errors.New("stable report projection source required")
	}
	var position int64
	err := s.db.QueryRowContext(ctx, `SELECT value FROM progress WHERE key=?`, "native-report/"+source).Scan(&position)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return position, err
}

func (s *Store) ApplyReportSource(ctx context.Context, source string, after, through int64, updates []SourceReport) (int64, error) {
	applied, e := s.ApplyReportSources(ctx, []SourceReportBatch{{Source: source, After: after, Through: through, Updates: updates}})
	return applied[source], e
}

// Already available updates from independent frontier shards need only one
// receiver commit. There is no batching timer, and no source is acknowledged
// before this transaction commits. Caps apply to the WHOLE batch, not per shard.
func (s *Store) ApplyReportSources(ctx context.Context, batches []SourceReportBatch) (map[string]int64, error) {
	return s.ApplyReportSourcesObserved(ctx, batches, nil)
}

// ApplyReportSourcesObserved adds bounded phase timings to the same receiving
// transaction. Finish includes commit and other callbacks in a shared commit;
// it is not presented as isolated device sync time.
func (s *Store) ApplyReportSourcesObserved(ctx context.Context, batches []SourceReportBatch, observe func(string, time.Duration)) (map[string]int64, error) {
	region := trace.StartRegion(ctx, "report_projection")
	defer region.End()
	started := time.Now()
	var prepared, policyWait, writerWait, statements, finish time.Duration
	var commit time.Duration
	defer func() {
		if observe != nil {
			if commit > 0 {
				observe("frontier_projection_commit", commit)
			}
			for i, name := range []string{"frontier_projection_validate", "frontier_projection_policy_wait", "frontier_projection_writer_wait", "frontier_projection_statements", "frontier_projection_finish"} {
				duration := []time.Duration{prepared, policyWait, writerWait, statements, finish}[i]
				if duration > 0 {
					observe(name, duration)
				}
			}
		}
	}()

	if len(batches) < 1 || len(batches) > 8 {
		return nil, errors.New("bounded report sources required")
	}
	encoded, e := json.Marshal(batches)
	if e != nil || len(encoded) > 4<<20 {
		return nil, errors.New("report projection exceeds byte budget")
	}
	if e = json.Unmarshal(encoded, &batches); e != nil {
		return nil, e
	}
	refs := []string{}
	sources := map[string]bool{}
	rows, events := 0, 0
	for batchIndex := range batches {
		batch := &batches[batchIndex]
		if !validRepeatedSource(batch.Source) || sources[batch.Source] || batch.After < 0 || batch.Through < batch.After {
			return nil, errors.New("ordered unique report source required")
		}
		sources[batch.Source] = true
		previous := batch.After
		for updateIndex := range batch.Updates {
			u := &batch.Updates[updateIndex]
			filtered, familyRefs, err := filterRepeatedUpdates(s.policy, u.Repeated)
			if err != nil {
				return nil, err
			}
			u.Repeated = filtered
			traps, trapRefs, err := filterTrapUpdates(s.policy, u.Traps)
			if err != nil {
				return nil, err
			}
			u.Traps = traps
			refs = append(refs, trapRefs...)
			refs = append(refs, familyRefs...)
			if len(u.Repeated) > 128 {
				return nil, errors.New("too many repeated-page updates")
			}
			events++
			rows += SourceReportRows(*u)
			if events > 128 || rows > 512 || u.Sequence <= previous || u.Sequence > batch.Through || len(u.Edges) > 128 || len(u.Visited) > 128 {
				return nil, errors.New("report projection exceeds bounded source range")
			}
			previous = u.Sequence
			if err := validateURLTransitions(*u); err != nil {
				return nil, err
			}
			for _, edge := range u.Edges {
				refs = append(refs, edge.URI, edge.Origin)
			}
			refs = append(refs, u.Visited...)

			if u.Record != nil {
				refs = append(refs, u.Record.URI, u.Record.Redirect)
			}
		}
	}
	applied := map[string]int64{}
	progressed := false
	prepared = time.Since(started)
	policyAt := time.Now()
	entered := false
	e = s.policy.GuardMany(refs, func() error {
		entered = true
		policyWait = time.Since(policyAt)
		queued := time.Now()
		first := true
		result := s.coalescedCommitObserved(ctx, func(tx *sql.Tx) error {
			if first {
				writerWait = time.Since(queued)
				first = false
			}
			bodyAt := time.Now()
			defer func() { statements += time.Since(bodyAt) }()
			applied = map[string]int64{} // Reset when a coalesced transaction retries.
			progressed = false
			cache := newWriteCache()
			defer cache.close()
			for _, batch := range batches {
				position, err := s.applyReportSourceTx(ctx, tx, cache, batch, func() { progressed = true })
				if err != nil {
					return err
				}
				applied[batch.Source] = position
			}
			return nil
		}, func(elapsed time.Duration) { commit += elapsed })
		finish = max(time.Duration(0), time.Since(queued)-writerWait-statements)
		return result
	})
	if !entered {
		policyWait = time.Since(policyAt)
	}
	if errors.Is(e, protection.ErrBlocked) {
		return nil, protection.ErrChanged
	}
	if e != nil {
		return nil, e
	}
	if progressed && observe != nil {
		observe("frontier_projection_progress", time.Since(started))
	}
	return applied, nil
}

func (s *Store) applyReportSourceTx(ctx context.Context, tx *sql.Tx, cache *writeCache, batch SourceReportBatch, onProgress ...func()) (int64, error) {
	var applied int64
	e := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key=?`, "native-report/"+batch.Source).Scan(&applied)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return 0, e
	}
	if applied < batch.After {
		return 0, errors.New("report projection source checkpoint gap")
	}
	if applied >= batch.Through {
		return applied, nil
	}
	if err := ensureURLAccountingMode(ctx, tx, batch.Updates, applied); err != nil {
		return 0, err
	}
	if err := applySourceGraphTx(ctx, tx, cache, batch.Updates, applied); err != nil {
		return 0, err
	}
	var familyRevision int64
	familyLoaded := false
	familyEpoch := ""
	for _, u := range batch.Updates {
		if u.Sequence <= applied {
			continue
		}
		if e = applyTrapUpdatesTx(ctx, tx, u.Traps); e != nil {
			return 0, e
		}
		if u.Record != nil {
			if e = s.insertRecord(ctx, tx, *u.Record, cache); e != nil {
				return 0, e
			}
		}

		for _, change := range u.Repeated {
			if !familyLoaded {
				if e = tx.QueryRowContext(ctx, `SELECT revision FROM repeated_meta WHERE id=1`).Scan(&familyRevision); e != nil {
					return 0, e
				}
				familyLoaded = true
			}
			familyRevision++
			change.Revision = familyRevision
			familyEpoch = change.Epoch
			if e = applyRepeatedRows(tx, change); e != nil {
				return 0, e
			}
		}
	}
	if err := s.applyURLRemovalCounts(ctx, tx, cache, batch.Updates, applied); err != nil {
		return 0, err
	}
	if familyLoaded {
		if _, e = tx.ExecContext(ctx, `UPDATE repeated_meta SET revision=?,epoch=? WHERE id=1`, familyRevision, familyEpoch); e != nil {
			return 0, e
		}
		// Activate the existing family-writer fence only when this stream actually
		// projects family state, independently of metadata-only source progress.
		if _, e = tx.ExecContext(ctx, `INSERT INTO repeated_sources(source,sequence) VALUES(?,?) ON CONFLICT(source) DO UPDATE SET sequence=MAX(sequence,excluded.sequence)`, "native-report/"+batch.Source, batch.Through); e != nil {
			return 0, e
		}
	}

	if _, e = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "native-report/"+batch.Source, batch.Through); e != nil {
		return 0, e
	}
	s.writer.nativeTxAdvanced = true
	for _, notify := range onProgress {
		if notify != nil {
			notify()
		}
	}
	return batch.Through, nil
}
