package report

import (
	"context"
	"database/sql"
)

// writeCache lives for one bounded transaction. It reuses SQL preparation,
// never transaction state or URL identities across deliveries.
type writeCache struct {
	hosts      map[string]int64
	normalized map[string]normalizedReportURL
	edges      map[[2]int64]bool
	statements map[string]*sql.Stmt
}

type normalizedReportURL struct {
	uri, host string
}

func (c *writeCache) normalize(raw string) (string, string, error) {
	if known, ok := c.normalized[raw]; ok {
		return known.uri, known.host, nil
	}
	uri, host, err := Normalize(raw)
	if err == nil {
		c.normalized[raw] = normalizedReportURL{uri, host}
	}
	return uri, host, err
}

func newWriteCache() *writeCache {
	return &writeCache{hosts: map[string]int64{}, normalized: map[string]normalizedReportURL{}, edges: map[[2]int64]bool{}, statements: map[string]*sql.Stmt{}}
}
func (c *writeCache) close() {
	for _, stmt := range c.statements {
		stmt.Close()
	}
}
func cachedStmt(ctx context.Context, tx *sql.Tx, q string, caches []*writeCache) (*sql.Stmt, error) {
	if len(caches) > 0 {
		if stmt := caches[0].statements[q]; stmt != nil {
			return stmt, nil
		}
	}
	stmt, err := tx.PrepareContext(ctx, q)
	if err == nil && len(caches) > 0 {
		caches[0].statements[q] = stmt
	}
	return stmt, err
}
func execWrite(ctx context.Context, tx *sql.Tx, q string, caches []*writeCache, args ...interface{}) (sql.Result, error) {
	if len(caches) == 0 {
		return tx.ExecContext(ctx, q, args...)
	}
	stmt, err := cachedStmt(ctx, tx, q, caches)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}
