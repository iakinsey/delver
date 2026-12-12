package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sort"
)

type sourceURLWrite struct {
	hash      [32]byte
	host      int64
	responded bool
}

// Keep the existing transaction and tables, but visit URL keys in storage
// order and finish that relation before updating edges. This avoids repeatedly
// evicting dirty URL/index pages while alternating between the two relations.
// Host IDs are still allocated in input order; counters and receiving progress
// remain part of the same synchronous transaction.
func applySourceGraphTx(ctx context.Context, tx *sql.Tx, cache *writeCache, updates []SourceReport, after int64) error {
	var accounting *bool
	for _, u := range updates {
		// Metadata-only events without URL transitions do not change accounting
		// mode. A failed saved record may carry a known-only transition.
		if u.Sequence <= after || len(u.Edges)+len(u.Visited)+len(u.URLChanges) == 0 {
			continue
		}
		if accounting == nil {
			mode := u.AccountURLs
			accounting = &mode
		} else if *accounting != u.AccountURLs {
			return errors.New("mixed URL accounting modes require a drained source")
		}
	}
	accounted := accounting != nil && *accounting
	urls := make([]sourceURLWrite, 0)
	positions := make(map[string]int)
	edges := make([][2]int64, 0)
	pairs := make(map[[2]int64]bool)
	addURL := func(raw string, responded bool) (int64, error) {
		uri, name, err := cache.normalize(raw)
		if err != nil {
			return 0, err
		}
		id, err := hostID(ctx, tx, name, cache)
		if err != nil {
			return 0, err
		}
		if position, ok := positions[uri]; ok {
			urls[position].responded = urls[position].responded || responded
		} else {
			positions[uri] = len(urls)
			urls = append(urls, sourceURLWrite{hash: sha256.Sum256([]byte(uri)), host: id, responded: responded})
		}
		return id, nil
	}
	for _, u := range updates {
		if u.Sequence <= after {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, edge := range u.Edges {
			target, err := addURL(edge.URI, false)
			if err != nil {
				return err
			}
			if edge.Origin == "" {
				continue
			}
			_, name, err := cache.normalize(edge.Origin)
			if err != nil {
				return err
			}
			origin, err := hostID(ctx, tx, name, cache)
			if err != nil {
				return err
			}
			pair := [2]int64{origin, target}
			if origin != target && !cache.edges[pair] && !pairs[pair] {
				pairs[pair] = true
				edges = append(edges, pair)
			}
		}
		for _, uri := range u.Visited {
			if _, err := addURL(uri, true); err != nil {
				return err
			}
		}
	}
	if !accounted {
		sort.Slice(urls, func(i, j int) bool { return bytes.Compare(urls[i].hash[:], urls[j].hash[:]) < 0 })
		for _, u := range urls {
			if _, err := execWrite(ctx, tx, `INSERT OR IGNORE INTO urls(key,host) VALUES(?,?)`, []*writeCache{cache}, u.hash[:], u.host); err != nil {
				return err
			}
			if u.responded {
				if _, err := execWrite(ctx, tx, `UPDATE urls SET responded=1 WHERE key=? AND responded=0`, []*writeCache{cache}, u.hash[:]); err != nil {
					return err
				}
			}
		}
	} else if err := applyURLTransitionCounts(ctx, tx, cache, updates, after); err != nil {
		return err
	}

	sort.Slice(edges, func(i, j int) bool {
		return edges[i][0] < edges[j][0] || edges[i][0] == edges[j][0] && edges[i][1] < edges[j][1]
	})
	for _, pair := range edges {
		if _, err := execWrite(ctx, tx, `INSERT OR IGNORE INTO edges(source,target) VALUES(?,?)`, []*writeCache{cache}, pair[0], pair[1]); err != nil {
			return err
		}
		cache.edges[pair] = true
	}
	return nil
}
