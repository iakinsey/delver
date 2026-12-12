package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"hash"
)

// URLReceipt contains the complete legacy receipt representation. Legacy
// reports stored URL hashes, not the original URL strings.
type URLReceipt struct {
	Key     [32]byte
	Host    string
	Visited bool
}

// URLReceiptReader streams ordered metadata for owner-controlled migrations.
// It does not carry page content or change worker/queue contracts.
type URLReceiptReader interface {
	Next(context.Context, int) ([]URLReceipt, bool, error)
	Close() error
}

type URLReceiptSnapshot struct {
	tx       *sql.Tx
	after    []byte
	Counts   Counts
	finished bool
}

// NativeURLAccountingActive is used by owner-controlled startup recovery. It
// does not infer authority from the continued presence of the legacy shadow.
func (s *Store) NativeURLAccountingActive(ctx context.Context) (bool, error) {
	var mode int
	err := s.db.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&mode)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if mode != 1 {
		return false, errors.New("unsupported native URL accounting mode")
	}
	return true, nil
}

func (s *Store) OpenURLReceiptSnapshot(ctx context.Context) (*URLReceiptSnapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*URLReceiptSnapshot, error) { tx.Rollback(); return nil, e }
	var mode int
	err = tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&mode)
	if err != nil && err != sql.ErrNoRows {
		return fail(err)
	}
	if mode == 1 {
		return fail(errors.New("SQL URL receipts are no longer authoritative"))
	}
	snap := &URLReceiptSnapshot{tx: tx}
	err = tx.QueryRowContext(ctx, `SELECT known,visited,known-visited,host_count,edge_count,revision,partial FROM meta WHERE id=1`).Scan(&snap.Counts.Known, &snap.Counts.Visited, &snap.Counts.NotVisited, &snap.Counts.Hosts, &snap.Counts.Edges, &snap.Counts.Revision, &snap.Counts.Partial)
	if err != nil {
		return fail(err)
	}
	return snap, nil
}
func (s *URLReceiptSnapshot) Next(ctx context.Context, limit int) ([]URLReceipt, bool, error) {
	if limit < 1 || limit > 128 {
		return nil, false, errors.New("URL receipt batch must contain1–128 records")
	}
	if s.finished {
		return nil, true, nil
	}
	query := `SELECT u.key,h.name,u.responded FROM urls u JOIN hosts h ON h.id=u.host`
	args := []interface{}{}
	if s.after != nil {
		query += ` WHERE u.key>?`
		args = append(args, s.after)
	}
	query += ` ORDER BY u.key LIMIT ?`
	args = append(args, limit)
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]URLReceipt, 0, limit)
	for rows.Next() {
		var raw []byte
		var r URLReceipt
		if err = rows.Scan(&raw, &r.Host, &r.Visited); err != nil {
			return nil, false, err
		}
		if len(raw) != 32 {
			return nil, false, errors.New("invalid legacy URL receipt key")
		}
		copy(r.Key[:], raw)
		out = append(out, r)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > 0 {
		s.after = append([]byte(nil), out[len(out)-1].Key[:]...)
	}
	s.finished = len(out) < limit
	return out, s.finished, nil
}
func (s *URLReceiptSnapshot) Close() error {
	if s.tx == nil {
		return nil
	}
	err := s.tx.Rollback()
	s.tx = nil
	return err
}

// HashURLReceipt defines the ordered, body-free migration/reverse-projection
// digest. Callers must merge shard streams in full-key order before hashing.
func HashURLReceipt(h hash.Hash, r URLReceipt) {
	h.Write(r.Key[:])
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(r.Host)))
	h.Write(size[:])
	h.Write([]byte(r.Host))
	flag := byte(0)
	if r.Visited {
		flag = 1
	}
	h.Write([]byte{flag})
}
func receiptDigestTx(ctx context.Context, tx *sql.Tx) (digest [32]byte, known, visited int64, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT u.key,h.name,u.responded FROM urls u JOIN hosts h ON h.id=u.host ORDER BY u.key`)
	if err != nil {
		return digest, 0, 0, err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var raw []byte
		var r URLReceipt
		if err = rows.Scan(&raw, &r.Host, &r.Visited); err != nil {
			return digest, 0, 0, err
		}
		if len(raw) != 32 {
			return digest, 0, 0, errors.New("invalid legacy URL receipt")
		}
		copy(r.Key[:], raw)
		HashURLReceipt(h, r)
		known++
		if r.Visited {
			visited++
		}
	}
	if err = rows.Err(); err != nil {
		return digest, 0, 0, err
	}
	copy(digest[:], h.Sum(nil))
	return
}

// ActivateNativeURLAccounting is an administrative cutover, not a publisher
// operation. It proves the imported logical set against a serialized source
// snapshot before fencing every legacy URL writer.
func (s *Store) ActivateNativeURLAccounting(ctx context.Context, expected [32]byte, known, visited int64) error {
	return s.batch(ctx, func(tx *sql.Tx) error {
		proofKey := fmt.Sprintf("native-url-activation/%x", expected)
		stamp := make([]byte, 16)
		binary.BigEndian.PutUint64(stamp[:8], uint64(known))
		binary.BigEndian.PutUint64(stamp[8:], uint64(visited))
		var active int
		modeErr := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&active)
		if modeErr != nil && modeErr != sql.ErrNoRows {
			return modeErr
		}
		if active == 1 {
			var done []byte
			if err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key=?`, proofKey).Scan(&done); err != nil || !bytes.Equal(done, stamp) {
				return errors.New("another native URL activation is already active")
			}
			return nil
		}
		digest, k, v, err := receiptDigestTx(ctx, tx)
		if err != nil {
			return err
		}
		if digest != expected || k != known || v != visited {
			return errors.New("URL accounting import does not match legacy source")
		}
		var mk, mv int64
		if err = tx.QueryRowContext(ctx, `SELECT known,visited FROM meta WHERE id=1`).Scan(&mk, &mv); err != nil {
			return err
		}
		if mk != k || mv != v {
			return errors.New("legacy URL counters disagree with receipts")
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('native-url-accounting-mode',1) ON CONFLICT(key) DO UPDATE SET value=1`); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, proofKey, stamp)
		return err
	})
}

// Reverse projection is staged while native URL writers are stopped. The old
// receipt table remains intact until the new set and counters are verified.
func (s *Store) BeginLegacyURLReceiptRestore(ctx context.Context, id string) error {
	if !validRepeatedSource(id) {
		return errors.New("stable restore identity required")
	}
	return s.batch(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='url-restore-active'`).Scan(&current)
		if err == nil {
			if current != id {
				return errors.New("another URL restore is active")
			}
			return nil
		}
		if err != sql.ErrNoRows {
			return err
		}
		var mode int
		if err = tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='native-url-accounting-mode'`).Scan(&mode); err != nil || mode != 1 {
			return errors.New("native accounting must be active before reverse projection")
		}
		if _, err = tx.ExecContext(ctx, `CREATE TABLE url_receipt_restore(key BLOB PRIMARY KEY,host INTEGER NOT NULL REFERENCES hosts(id),responded INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('url-restore-active',?)`, id); err != nil {
			return err
		}
		policy := ""
		if s.policy != nil {
			policy = s.policy.DestinationDigest()
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('url-restore-policy',?)`, policy)
		return err
	})
}
func (s *Store) AppendLegacyURLReceiptRestore(ctx context.Context, id string, rows []URLReceipt) error {
	if len(rows) < 1 || len(rows) > 128 {
		return errors.New("URL restore batch must contain1–128 receipts")
	}
	for n, r := range rows {
		if n > 0 && bytes.Compare(rows[n-1].Key[:], r.Key[:]) >= 0 {
			return errors.New("URL restore must be ordered")
		}
	}
	return s.batch(ctx, func(tx *sql.Tx) error {
		if err := s.checkURLRestore(ctx, tx, id); err != nil {
			return err
		}
		var cursor []byte
		err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='url-restore-cursor'`).Scan(&cursor)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		replay := len(cursor) > 0 && bytes.Compare(cursor, rows[len(rows)-1].Key[:]) >= 0
		if len(cursor) > 0 && !replay && bytes.Compare(rows[0].Key[:], cursor) <= 0 {
			return errors.New("partially overlapping URL restore batch")
		}
		for _, r := range rows {
			var host int64
			if err = tx.QueryRowContext(ctx, `SELECT id FROM hosts WHERE name=?`, r.Host).Scan(&host); err != nil {
				return errors.New("restore host missing; report projection must finish first")
			}
			if replay {
				var priorHost int64
				var priorVisited bool
				if err = tx.QueryRowContext(ctx, `SELECT host,responded FROM url_receipt_restore WHERE key=?`, r.Key[:]).Scan(&priorHost, &priorVisited); err != nil || priorHost != host || priorVisited != r.Visited {
					return errors.New("URL restore replay differs from staged data")
				}
				continue
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO url_receipt_restore(key,host,responded) VALUES(?,?,?)`, r.Key[:], host, r.Visited); err != nil {
				return err
			}
		}
		if replay {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES('url-restore-cursor',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, rows[len(rows)-1].Key[:])
		return err
	})
}
func (s *Store) checkURLRestore(ctx context.Context, tx *sql.Tx, id string) error {
	var active, policy string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='url-restore-active'`).Scan(&active); err != nil {
		return err
	}
	if active != id {
		return errors.New("URL restore identity conflict")
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key='url-restore-policy'`).Scan(&policy); err != nil {
		return err
	}
	current := ""
	if s.policy != nil {
		current = s.policy.DestinationDigest()
	}
	if current != policy {
		return errors.New("URL restore protection policy changed")
	}
	return nil
}
func (s *Store) FinishLegacyURLReceiptRestore(ctx context.Context, id string, expected [32]byte, known, visited int64) error {
	return s.batch(ctx, func(tx *sql.Tx) error {
		stamp := make([]byte, 48)
		copy(stamp, expected[:])
		binary.BigEndian.PutUint64(stamp[32:40], uint64(known))
		binary.BigEndian.PutUint64(stamp[40:], uint64(visited))
		doneKey := "url-restore-done/" + id
		var prior []byte
		priorErr := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key=?`, doneKey).Scan(&prior)
		if priorErr == nil {
			if !bytes.Equal(prior, stamp) {
				return errors.New("URL restore completion identity conflict")
			}
			return nil
		}
		if priorErr != sql.ErrNoRows {
			return priorErr
		}
		if err := s.checkURLRestore(ctx, tx, id); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT u.key,h.name,u.responded FROM url_receipt_restore u JOIN hosts h ON h.id=u.host ORDER BY u.key`)
		if err != nil {
			return err
		}
		h := sha256.New()
		var k, v int64
		for rows.Next() {
			var raw []byte
			var r URLReceipt
			if err = rows.Scan(&raw, &r.Host, &r.Visited); err != nil {
				rows.Close()
				return err
			}
			if len(raw) != 32 {
				rows.Close()
				return errors.New("invalid restored receipt")
			}
			copy(r.Key[:], raw)
			HashURLReceipt(h, r)
			k++
			if r.Visited {
				v++
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		var digest [32]byte
		copy(digest[:], h.Sum(nil))
		if digest != expected || k != known || v != visited {
			return errors.New("URL reverse projection digest or counts mismatch")
		}
		if err = s.verifyRestorePolicy(ctx, tx); err != nil {
			return err
		}
		var mk, mv int64
		if err = tx.QueryRowContext(ctx, `SELECT known,visited FROM meta WHERE id=1`).Scan(&mk, &mv); err != nil {
			return err
		}
		if mk != k || mv != v {
			return errors.New("native report counters do not match reverse projection")
		}
		for _, q := range []string{
			`CREATE TEMP TABLE url_restore_counts(host INTEGER PRIMARY KEY,known INTEGER,visited INTEGER)`,
			`INSERT INTO url_restore_counts SELECT host,count(*),sum(responded) FROM url_receipt_restore GROUP BY host`,
			`UPDATE hosts SET known=coalesce((SELECT known FROM url_restore_counts c WHERE c.host=hosts.id),0),visited=coalesce((SELECT visited FROM url_restore_counts c WHERE c.host=hosts.id),0)`,
			`DROP TABLE url_restore_counts`,
			`DROP TABLE urls`,
			`ALTER TABLE url_receipt_restore RENAME TO urls`,
			`CREATE TRIGGER new_url AFTER INSERT ON urls BEGIN UPDATE meta SET known=known+1 WHERE id=1; UPDATE hosts SET known=known+1 WHERE id=NEW.host; END`,
			`CREATE TRIGGER received AFTER UPDATE OF responded ON urls WHEN OLD.responded=0 AND NEW.responded=1 BEGIN UPDATE meta SET visited=visited+1 WHERE id=1; UPDATE hosts SET visited=visited+1 WHERE id=NEW.host; END`,
			`DELETE FROM progress WHERE key IN('native-url-accounting-mode','url-restore-active','url-restore-policy','url-restore-cursor')`,
		} {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES(?,?)`, doneKey, stamp)
		return err
	})
}
func (s *Store) verifyRestorePolicy(ctx context.Context, tx *sql.Tx) error {
	if s.policy == nil {
		return nil
	}
	p := s.policy.RecoveryPolicy()
	matcher := protection.NewMatcher(p.Entries, p.Targets)
	hosts, err := tx.QueryContext(ctx, `SELECT DISTINCT h.name FROM url_receipt_restore u JOIN hosts h ON h.id=u.host`)
	if err != nil {
		return err
	}
	for hosts.Next() {
		var host string
		if err = hosts.Scan(&host); err != nil {
			hosts.Close()
			return err
		}
		if matcher.MatchesDomain(host) {
			hosts.Close()
			return errors.New("blocked host remains in URL reverse projection")
		}
	}
	if err = hosts.Err(); err != nil {
		hosts.Close()
		return err
	}
	hosts.Close()
	for _, entry := range p.Entries {
		if entry.Domain {
			continue
		}
		uri, _, e := Normalize(entry.Value)
		if e != nil {
			return e
		}
		key := sha256.Sum256([]byte(uri))
		var exists bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM url_receipt_restore WHERE key=?)`, key[:]).Scan(&exists); e != nil {
			return e
		}
		if exists {
			return errors.New("blocked URL remains in reverse projection")
		}
	}
	return nil
}
