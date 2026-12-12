package report

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
)

// HasGraphFacts checks committed exact-host facts, not URL accounting or
// scheduling eligibility. The caller must prove those separately before
// treating a discovery as redundant. No graph traversal or writes occur here.
func (s *Store) HasGraphFacts(ctx context.Context, edges []URL) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.closed.Load() {
		return false, sql.ErrConnDone
	}
	if len(edges) == 0 {
		return true, nil
	}
	query, args, err := graphFactsQuery(edges)
	if err != nil {
		return false, err
	}
	var present bool
	// An optional proof must not inherit the ordinary writer's busy timeout.
	// A short-lived read-only connection fails open to normal durable delivery
	// when the ledger is busy; it cannot change connection settings in the pool.
	location := url.URL{Scheme: "file", Path: s.path}
	location.RawQuery = url.Values{"mode": {"ro"}, "_busy_timeout": {"0"}, "_query_only": {"1"}, "_cache_size": {"-64"}}.Encode()
	reader, err := sql.Open("sqlite3", location.String())
	if err != nil {
		return false, err
	}
	defer reader.Close()
	reader.SetMaxOpenConns(1)
	reader.SetMaxIdleConns(0)
	err = reader.QueryRowContext(ctx, query, args...).Scan(&present)
	if err == nil && s.closed.Load() {
		return false, sql.ErrConnDone
	}
	return present, err
}

func graphFactsQuery(edges []URL) (string, []interface{}, error) {
	if len(edges) == 0 || len(edges) > 128 {
		return "", nil, errors.New("bounded graph facts required")
	}
	var values []string
	var args []interface{}
	seen := map[[2]string]bool{}
	bytes := 0
	for _, edge := range edges {
		bytes += len(edge.URI) + len(edge.Origin)
		if bytes > 1<<20 {
			return "", nil, errors.New("graph facts exceed byte bound")
		}
		_, target, err := Normalize(edge.URI)
		if err != nil {
			return "", nil, err
		}
		origin := ""
		if edge.Origin != "" {
			_, origin, err = Normalize(edge.Origin)
			if err != nil {
				return "", nil, err
			}
		}
		pair := [2]string{origin, target}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		values = append(values, "(?,?)")
		args = append(args, origin, target)
	}
	query := `WITH wanted(source,target) AS (VALUES ` + strings.Join(values, ",") + `)
 SELECT NOT EXISTS (
 SELECT 1 FROM wanted w
 LEFT JOIN hosts t ON t.name=w.target
 LEFT JOIN hosts s ON s.name=w.source
 LEFT JOIN edges e ON e.source=s.id AND e.target=t.id
 WHERE t.id IS NULL OR (w.source<>'' AND
 (s.id IS NULL OR (s.id<>t.id AND e.source IS NULL))))`
	return query, args, nil
}
