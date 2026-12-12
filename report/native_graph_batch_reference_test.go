package report

// Frozen pre-optimization receiver for differential write-order checks.
import (
	"context"
	"database/sql"
	"errors"
)

func (s *Store) applyReferenceReportSourceTx(ctx context.Context, tx *sql.Tx, cache *writeCache, batch SourceReportBatch) (int64, error) {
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
	var familyRevision int64
	familyLoaded := false
	familyEpoch := ""
	for _, u := range batch.Updates {
		if u.Sequence <= applied {
			continue
		}
		for _, edge := range u.Edges {
			uri, host, e := cache.normalize(edge.URI)
			if e != nil {
				return 0, e
			}
			target, e := recordNormalizedURL(ctx, tx, uri, host, false, cache)
			if e != nil {
				return 0, e
			}
			if edge.Origin != "" {
				_, name, e := cache.normalize(edge.Origin)
				if e != nil {
					return 0, e
				}
				origin, e := hostID(ctx, tx, name, cache)
				if e != nil {
					return 0, e
				}
				pair := [2]int64{origin, target}
				if origin != target && !cache.edges[pair] {
					if _, e = execWrite(ctx, tx, `INSERT OR IGNORE INTO edges(source,target) VALUES(?,?)`, []*writeCache{cache}, origin, target); e != nil {
						return 0, e
					}
					cache.edges[pair] = true
				}
			}
		}
		for _, uri := range u.Visited {
			if _, e = recordURL(ctx, tx, uri, true, cache); e != nil {
				return 0, e
			}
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
	return batch.Through, nil
}
