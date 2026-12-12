package originfrontier

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/iakinsey/delver/protection"
)

type OriginHandoff struct {
	Epoch uint64
	Token string
}
type OriginDigest struct {
	SHA256                      string
	Requests, Origins           int64
	StagedPages, StagedRequests int64
}

func (s *OriginStore) admin(ctx context.Context, fn func(*sql.DB) error) error {
	c := originMutation{ctx: ctx, admin: fn, done: make(chan error, 1)}
	select {
	case s.commands <- c:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return ErrClosed
	}
	select {
	case err := <-c.done:
		return err
	case <-s.done:
		return ErrClosed
	}
}

// Freeze is idempotent for this owner. Queue integration must quiesce this
// physical shard's deliveries before invoking it. Other shards stay independent.
// Ordinary writes and head reads reject the frozen owner immediately afterward.
func (s *OriginStore) Freeze(ctx context.Context) (OriginHandoff, error) {
	out := OriginHandoff{Token: s.token}
	err := s.admin(ctx, func(db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var token, mode string
		if err = tx.QueryRowContext(ctx, "SELECT token,epoch,mode FROM owner WHERE id=1").Scan(&token, &out.Epoch, &mode); err != nil {
			return err
		}
		if token != s.token || (mode != "active" && mode != "frozen") {
			return ErrFenced
		}
		if mode == "active" {
			out.Epoch++
			if _, err = tx.ExecContext(ctx, "UPDATE owner SET mode='frozen',epoch=? WHERE id=1", out.Epoch); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	return out, err
}
func (s *OriginStore) ExportFrozen(ctx context.Context, path string) error {
	path = filepath.Clean(path)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("shard export destination must not exist")
	}
	return s.admin(ctx, func(db *sql.DB) error {
		var token, mode string
		if err := db.QueryRowContext(ctx, "SELECT token,mode FROM owner WHERE id=1").Scan(&token, &mode); err != nil {
			return err
		}
		if token != s.token || mode != "frozen" {
			return ErrFenced
		}
		if _, err := db.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		err = file.Sync()
		err = errors.Join(err, file.Close())
		if err != nil {
			return err
		}
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		return dir.Sync()
	})
}

// AdoptFrozen changes ownership only for the expected frozen snapshot. Calling
// it twice with the same handoff and new token is safe. It does not publish a
// workspace manifest: that integration and active-delivery fencing are pending.
func AdoptFrozenOriginStore(ctx context.Context, path, newToken string, handoff OriginHandoff, cacheMiB int, policy *protection.Policy) (*OriginStore, error) {
	if newToken == "" || newToken == handoff.Token {
		return nil, errors.New("a distinct destination owner is required")
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "_journal_mode=WAL&_synchronous=FULL"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	err = func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var token, mode string
		var epoch uint64
		if err = tx.QueryRowContext(ctx, "SELECT token,epoch,mode FROM owner WHERE id=1").Scan(&token, &epoch, &mode); err != nil {
			return err
		}
		if token == newToken && mode == "active" && epoch == handoff.Epoch+1 {
			return nil
		}
		if token != handoff.Token || mode != "frozen" || epoch != handoff.Epoch {
			return ErrFenced
		}
		if _, err = tx.ExecContext(ctx, "UPDATE owner SET token=?,mode='active',epoch=epoch+1 WHERE id=1", newToken); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE buckets SET token=?,epoch=epoch+1", newToken); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		db.Close()
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT bucket FROM buckets ORDER BY bucket")
	if err != nil {
		db.Close()
		return nil, err
	}
	buckets := []int{}
	for rows.Next() {
		var b int
		if err = rows.Scan(&b); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		buckets = append(buckets, b)
	}
	err = rows.Err()
	rows.Close()
	db.Close()
	if err != nil {
		return nil, err
	}
	return OpenOriginStore(ctx, path, newToken, buckets, cacheMiB, policy)
}
func (s *OriginStore) Digest(ctx context.Context) (OriginDigest, error) {
	result := OriginDigest{}
	hash := sha256.New()
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	// Ownership changes are intentionally excluded from the data digest.
	queries := []string{
		`SELECT r.id,r.url,o.origin,o.site,r.source,r.scope,r.depth,r.hops,r.repeated,r.message_id,r.request_id,r.queued_at,r.extra,r.attempts,r.last_error,r.state,r.outputs FROM requests r JOIN origins o ON o.oid=r.oid ORDER BY r.id`,
		`SELECT origin,site,pending,min_depth,min_id,max_depth,max_id,not_before,failures FROM origins ORDER BY origin`,
		`SELECT bucket FROM buckets ORDER BY bucket`,
		`SELECT bucket,next FROM bucket_allocations ORDER BY bucket`,
		`SELECT sequence,digest,payload,position,remaining FROM admission_pages ORDER BY sequence`,
		`SELECT pending,failed,completed,staged FROM totals WHERE id=1`,
	}
	for which, query := range queries {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return result, err
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			return result, err
		}
		for rows.Next() {
			values := make([]interface{}, len(cols))
			targets := make([]interface{}, len(cols))
			for i := range values {
				targets[i] = &values[i]
			}
			if err = rows.Scan(targets...); err != nil {
				rows.Close()
				return result, err
			}
			raw, err := json.Marshal(values)
			if err != nil {
				rows.Close()
				return result, err
			}
			hash.Write(raw)
			hash.Write([]byte{'\n'})
			if which == 0 {
				result.Requests++
			} else if which == 1 {
				result.Origins++
			} else if which == 4 {
				result.StagedPages++
				result.StagedRequests += values[4].(int64)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return result, err
		}
		hash.Write([]byte{0})
	}
	result.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	return result, tx.Commit()
}
