package frontiercodec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
)

func (l *Lab) internNormalizedPart(ctx context.Context, m Manifest, owner Owner, s *SQLite, refs []IdentityRef) ([]IdentityRef, error) {
	if err := s.PrepareNormalized(ctx); err != nil {
		return nil, err
	}
	resolved := append([]IdentityRef(nil), refs...)
	found := make([]bool, len(refs))
	needed := map[uint16]int{}
	for i, ref := range refs {
		digest := sha256.Sum256([]byte(ref.URI))
		var id int64
		var origin, canonicalSite string
		err := s.db.QueryRowContext(ctx, "SELECT u.id,u.origin,o.site FROM urls u JOIN origins o ON o.origin=u.origin WHERE u.digest=? AND u.uri=? LIMIT 1", digest[:], ref.URI).Scan(&id, &origin, &canonicalSite)
		if err == nil {
			if ref.ID > 0 && ref.ID != id || ref.Origin != origin || ref.Site != canonicalSite {
				return nil, errors.New("stable SQLite URL identity changed")
			}
			resolved[i].ID = id
			found[i] = true
		} else if err != sql.ErrNoRows {
			return nil, err
		} else {
			if ref.ID > 0 && uint64(ref.ID) >= m.AllocationBase {
				return nil, errors.New("unknown imported ID overlaps native allocation ranges")
			}
			if ref.ID == 0 {
				bucket, _ := m.CanonicalSiteBucket(ref.Site)
				needed[bucket]++
			}
		}
	}
	// Range durability precedes exposing a URL identity; never try to acquire
	// another transaction while holding SQLite's single writer connection.
	if err := l.reserveInternRanges(ctx, owner, s, needed); err != nil {
		return nil, err
	}
	any := false
	for _, exists := range found {
		any = any || !exists
	}
	if !any {
		return resolved, ctx.Err()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for i, ref := range resolved {
		if found[i] {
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
		var occupied string
		err = tx.QueryRowContext(ctx, "SELECT uri FROM urls WHERE id=?", ref.ID).Scan(&occupied)
		if err == nil {
			return nil, errors.New("SQLite stable ID reassigned")
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO origins(origin,site) VALUES(?,?) ON CONFLICT(origin) DO UPDATE SET site=CASE WHEN origins.site='' THEN excluded.site ELSE origins.site END`, ref.Origin, ref.Site); err != nil {
			return nil, err
		}
		var canonicalSite string
		if err = tx.QueryRowContext(ctx, "SELECT site FROM origins WHERE origin=?", ref.Origin).Scan(&canonicalSite); err != nil {
			return nil, err
		}
		if canonicalSite != ref.Site {
			return nil, errors.New("canonical SQLite site identity changed")
		}
		digest := sha256.Sum256([]byte(ref.URI))
		if _, err = tx.ExecContext(ctx, "INSERT INTO urls VALUES(?,?,?,?)", ref.ID, ref.URI, digest[:], ref.Origin); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return resolved, nil
}
