package report

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
)

// RestoreLegacyRepeatedProjection is the paused cutover after verified URL
// reverse projection. Preserve the current family rows and epoch; replace only
// writer ownership and its global watermark. A delayed native writer remains
// fenced by the enclosing workspace operation until backend activation.
func (s *Store) RestoreLegacyRepeatedProjection(ctx context.Context, id string, revision int64) error {
	if !validRepeatedSource(id) || revision < 0 || revision == math.MaxInt64 {
		return errors.New("stable restore identity and available revision required")
	}
	return s.batch(ctx, func(tx *sql.Tx) error {
		key := "repeated-restore-done/" + id
		var prior int64
		if err := tx.QueryRowContext(ctx, `SELECT value FROM progress WHERE key=?`, key).Scan(&prior); err == nil {
			if prior != revision {
				return errors.New("repeated restore revision conflict")
			}
			return nil
		} else if err != sql.ErrNoRows {
			return err
		}
		var verified bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM progress WHERE key=?)`, "url-restore-done/"+id).Scan(&verified); err != nil {
			return err
		}
		if !verified {
			return errors.New("verified URL reverse projection required before releasing native reports")
		}
		var native bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM progress WHERE key='native-url-accounting-mode')`).Scan(&native); err != nil {
			return err
		}
		if native {
			return errors.New("native URL writer remains active")
		}
		var current int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM repeated_meta WHERE id=1`).Scan(&current); err != nil {
			return err
		}
		if revision < current {
			return errors.New("legacy projection revision is behind the native receiver")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repeated_meta SET revision=? WHERE id=1`, revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repeated_sources`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO progress(key,value) VALUES(?,?)`, key, strconv.FormatInt(revision, 10))
		return err
	})
}
