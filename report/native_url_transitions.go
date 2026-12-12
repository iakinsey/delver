package report

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sort"
	"strings"
)

func transitionURI(u SourceReport, index uint16) (string, bool) {
	i := int(index)
	if i < len(u.Edges) {
		return u.Edges[i].URI, true
	}
	i -= len(u.Edges)
	if i < len(u.Visited) {
		return u.Visited[i], true
	}
	i -= len(u.Visited)
	if i == 0 && u.Record != nil {
		return u.Record.URI, true
	}
	return "", false
}
func validateURLTransitions(u SourceReport) error {
	if len(u.URLRemovals) > 128 {
		return errors.New("bounded native URL removals required")
	}
	if len(u.URLRemovals) > 0 && !u.AccountURLs {
		return errors.New("native removals require native accounting")
	}
	for _, r := range u.URLRemovals {
		if r.Host <= 0 || r.Known <= 0 || r.Visited < 0 || r.Visited > r.Known || r.HostDigest == ([32]byte{}) {
			return errors.New("invalid native URL removal")
		}
	}

	if !u.AccountURLs {
		if len(u.URLChanges) > 0 {
			return errors.New("URL transitions require native accounting")
		}
		return nil
	}
	if len(u.URLChanges) > 257 {
		return errors.New("bounded URL transitions required")
	}
	seen := map[string][2]bool{}
	visited := map[string]bool{}
	for _, uri := range u.Visited {
		normalized, _, err := Normalize(uri)
		if err != nil {
			return err
		}
		visited[normalized] = true
	}
	for _, change := range u.URLChanges {
		uri, ok := transitionURI(u, change.Index)
		if !ok || !change.Known && !change.Visited {
			return errors.New("invalid URL transition index or flags")
		}
		normalized, _, err := Normalize(uri)
		if err != nil {
			return err
		}
		prior := seen[normalized]
		if change.Known && prior[0] || change.Visited && (prior[1] || !visited[normalized]) {
			return errors.New("duplicate or unobserved URL transition")
		}
		seen[normalized] = [2]bool{prior[0] || change.Known, prior[1] || change.Visited}
	}
	return nil
}
func applyURLTransitionCounts(ctx context.Context, tx *sql.Tx, cache *writeCache, updates []SourceReport, after int64) error {
	type counts struct{ known, visited int64 }
	deltas := map[int64]counts{}
	var total counts
	for _, u := range updates {
		if u.Sequence <= after {
			continue
		}
		for _, change := range u.URLChanges {
			uri, ok := transitionURI(u, change.Index)
			if !ok {
				return errors.New("invalid native URL transition")
			}
			_, host, err := cache.normalize(uri)
			if err != nil {
				return err
			}
			id, err := hostID(ctx, tx, host, cache)
			if err != nil {
				return err
			}
			d := deltas[id]
			if change.Known {
				d.known++
				total.known++
			}
			if change.Visited {
				d.visited++
				total.visited++
			}
			deltas[id] = d
		}
	}
	ids := make([]int64, 0, len(deltas))
	for id := range deltas {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		d := deltas[id]
		result, err := execWrite(ctx, tx, `UPDATE hosts SET known=known+?,visited=visited+? WHERE id=? AND known+?>=visited+?`, []*writeCache{cache}, d.known, d.visited, id, d.known, d.visited)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("native URL host counter transition is inconsistent")
		}
	}
	if total.known+total.visited > 0 {
		result, err := execWrite(ctx, tx, `UPDATE meta SET known=known+?,visited=visited+? WHERE id=1 AND known+?>=visited+?`, []*writeCache{cache}, total.known, total.visited, total.known, total.visited)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("native URL total transition is inconsistent")
		}
	}
	return nil
}

// RebaseURLTransitions preserves markers when protection removes destinations
// or clears source relationships. Removed URLs cannot retain a counter effect.
func RebaseURLTransitions(before SourceReport, edges []URL, visited []string, records ...*SavedRecord) ([]URLTransition, error) {
	if err := validateURLTransitions(before); err != nil {
		return nil, err
	}
	if !before.AccountURLs {
		return nil, nil
	}
	changes := map[string][2]bool{}
	for _, c := range before.URLChanges {
		uri, _ := transitionURI(before, c.Index)
		normalized, _, err := Normalize(uri)
		if err != nil {
			return nil, err
		}
		v := changes[normalized]
		changes[normalized] = [2]bool{v[0] || c.Known, v[1] || c.Visited}
	}
	responded := map[string]bool{}
	for _, uri := range visited {
		n, _, err := Normalize(uri)
		if err != nil {
			return nil, err
		}
		responded[n] = true
	}
	var out []URLTransition
	seen := map[string]bool{}
	add := func(uri string, index int) error {
		n, _, err := Normalize(uri)
		if err != nil {
			return err
		}
		if seen[n] {
			return nil
		}
		seen[n] = true
		v := changes[n]
		if v[0] || v[1] && responded[n] {
			out = append(out, URLTransition{Index: uint16(index), Known: v[0], Visited: v[1] && responded[n]})
		}
		return nil
	}
	for i, edge := range edges {
		if err := add(edge.URI, i); err != nil {
			return nil, err
		}
	}
	for i, uri := range visited {
		if err := add(uri, len(edges)+i); err != nil {
			return nil, err
		}
	}
	record := before.Record
	if len(records) > 1 {
		return nil, errors.New("one retained record required")
	}
	if len(records) == 1 {
		record = records[0]
	}
	if record != nil {
		if err := add(record.URI, len(edges)+len(visited)); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// Activation against populated legacy receipts requires a verified migration;
// an ordinary source event cannot silently reinterpret existing accounting.
func ensureURLAccountingMode(ctx context.Context, tx *sql.Tx, updates []SourceReport, after int64) error {
	mode := -1
	for _, u := range updates {
		if u.Sequence <= after || len(u.Edges)+len(u.Visited)+len(u.URLChanges) == 0 {
			continue
		}
		next := 0
		if u.AccountURLs {
			next = 1
		}
		if mode >= 0 && mode != next {
			return errors.New("mixed URL accounting modes require a drained source")
		}
		mode = next
	}
	if mode < 0 {
		return nil
	}
	var active int
	err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&active)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if active == 1 {
		if mode == 0 {
			return errors.New("native URL accounting cannot accept legacy receipt writes")
		}
		return nil
	}
	if mode == 0 {
		return nil
	}
	var known, visited int64
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT known,visited,EXISTS(SELECT 1 FROM urls LIMIT 1) FROM meta WHERE id=1`).Scan(&known, &visited, &exists); err != nil {
		return err
	}
	if exists || known != 0 || visited != 0 {
		return errors.New("native URL accounting requires verified legacy import before activation")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('native-url-accounting-mode',1)`)
	return err
}

func requireLegacyURLWrites(ctx context.Context, tx *sql.Tx) error {
	var mode int
	err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&mode)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if mode == 1 {
		return errors.New("native URL accounting requires native discovery and response writes")
	}
	return nil
}

// URLAccountingHostIdentity is used only by the owning cleanup operation,
// after its protection block is durable. The digest fences row-ID reuse.
func (s *Store) URLAccountingHostIdentity(ctx context.Context, name string) (int64, [32]byte, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM hosts WHERE name=?`, name).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, [32]byte{}, nil
	}
	return id, sha256.Sum256([]byte(name)), err
}
func (s *Store) applyURLRemovalCounts(ctx context.Context, tx *sql.Tx, cache *writeCache, updates []SourceReport, after int64) error {
	var known, visited int64
	var legacyChecked, legacyReceipts bool
	for _, u := range updates {
		if u.Sequence <= after {
			continue
		}
		for _, r := range u.URLRemovals {
			var name string
			err := tx.QueryRowContext(ctx, `SELECT name FROM hosts WHERE id=?`, r.Host).Scan(&name)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if sha256.Sum256([]byte(name)) != r.HostDigest {
				continue
			}
			result, err := execWrite(ctx, tx, `UPDATE hosts SET known=known-?,visited=visited-? WHERE id=? AND known>=? AND visited>=? AND known-?>=visited-?`, []*writeCache{cache}, r.Known, r.Visited, r.Host, r.Known, r.Visited, r.Known, r.Visited)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("native URL purge counter underflow")
			}
			known += r.Known
			visited += r.Visited
			// Nonzero propagation uses this raw graph. Counter acknowledgments
			// can proceed now; the ordinary purge removes graph records after
			// it durably captures the incoming-link target set.
			if s.policy.PendingPropagationFor(name) {
				continue
			}
			if !legacyChecked {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM urls LIMIT 1)`).Scan(&legacyReceipts); err != nil {
					return err
				}
				legacyChecked = true
			}
			queries := []string{`DELETE FROM edges WHERE (source=? OR target=?) AND EXISTS(SELECT 1 FROM hosts WHERE id=? AND known=0)`}
			// A verified legacy import intentionally retains hash receipts.
			// Keep their host and site-index row until bounded ordinary purge
			// removes those copies; do not scan retained URL history here.
			if !legacyReceipts {
				queries = append(queries, `DELETE FROM site_hosts WHERE host=? AND EXISTS(SELECT 1 FROM hosts WHERE id=? AND known=0)`, `DELETE FROM hosts WHERE id=? AND known=0`)
			}
			for _, q := range queries {
				args := []interface{}{r.Host}
				if strings.Contains(q, "source=") {
					args = []interface{}{r.Host, r.Host, r.Host}
				} else if strings.Contains(q, "site_hosts") {
					args = []interface{}{r.Host, r.Host}
				}
				if _, err = tx.ExecContext(ctx, q, args...); err != nil {
					return err
				}
			}
		}
	}
	if known+visited == 0 {
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE meta SET known=known-?,visited=visited-?,host_count=(SELECT count(*) FROM hosts),edge_count=(SELECT count(*) FROM edges),revision=revision+1 WHERE id=1 AND known>=? AND visited>=? AND known-?>=visited-?`, known, visited, known, visited, known, visited)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("native URL purge total underflow")
	}
	return nil
}
