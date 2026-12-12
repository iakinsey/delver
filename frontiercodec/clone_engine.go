package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/dgraph-io/badger/v3"
)

// CloneEngine is an offline comparison tool, not a live ownership transfer.
// Existing bounded transfer walks preserve every key, ID and receipt. Only the
// physical engine differs. The destination is published after all owners have
// passed logical-hash verification and their synchronous handles have closed.
func (l *Lab) CloneEngine(ctx context.Context, output, kind string) (proofs []TransferProof, err error) {
	if l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() || l.memoryOnlyDiagnostic.Load() {
		return nil, ErrStaleOwner
	}
	l.manifestMu.Lock()
	m := l.manifest
	m.Owners = append([]Owner(nil), m.Owners...)
	l.manifestMu.Unlock()
	m.Engine = kind
	if err = m.Validate(); err != nil {
		return nil, err
	}
	if _, statErr := os.Lstat(output); !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("new clone destination required: %v", statErr)
	}
	building := output + ".building"
	dest, err := Create(building, m)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			if closeErr := dest.Close(); err == nil {
				err = closeErr
			}
		}
	}()
	// Independent owners copy concurrently under the same total cache budget.
	// No source or destination handle is closed until every owner has settled.
	proofs = make([]TransferProof, len(m.Owners))
	copyContext, cancel := context.WithCancel(ctx)
	defer cancel()
	failures := make(chan error, 1)
	var wait sync.WaitGroup
	for index, owner := range m.Owners {
		wait.Add(1)
		go func(index int, owner Owner) {
			defer wait.Done()
			copyErr := l.WithOwner(owner, func(source Engine) error {
				if sql, ok := source.(*SQLite); ok {
					var tables int
					if e := sql.db.QueryRowContext(copyContext, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'records'").Scan(&tables); e != nil {
						return e
					}
					if tables != 0 {
						return errors.New("normalized SQLite requires full-table export; KV clone refused")
					}
				}
				return dest.WithOwner(owner, func(target Engine) error {
					var before TransferProof
					var e error
					if bulk, ok := target.(*Badger); ok {
						before, e = cloneFreshBadger(copyContext, source, bulk)
					} else {
						before, e = Walk(copyContext, source, func(rows []Record) error {
							changes := make([]Mutation, len(rows))
							for i, row := range rows {
								changes[i] = Mutation{Record: row}
							}
							return cloneCommit(copyContext, target, changes)
						})
					}
					if e != nil {
						return e
					}
					after, e := Walk(copyContext, target, nil)
					if e != nil {
						return e
					}
					if before != after {
						return errors.New("engine clone logical verification failed")
					}
					proofs[index] = before
					return nil
				})
			})
			if copyErr != nil {
				select {
				case failures <- copyErr:
				default:
				}
				cancel()
			}
		}(index, owner)
	}
	wait.Wait()
	select {
	case copyErr := <-failures:
		return nil, copyErr
	default:
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = dest.Close(); err != nil {
		closed = true
		return nil, err
	}
	closed = true
	if err = os.Rename(building, output); err != nil {
		return nil, err
	}
	parent, err := os.Open(filepath.Dir(output))
	if err != nil {
		return nil, err
	}
	err = parent.Sync()
	closeErr := parent.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return proofs, nil
}

func cloneCommit(ctx context.Context, target Engine, changes []Mutation) error {
	err := target.Commit(ctx, changes)
	if errors.Is(err, badger.ErrTxnTooBig) && len(changes) > 1 {
		mid := len(changes) / 2
		if err = cloneCommit(ctx, target, changes[:mid]); err != nil {
			return err
		}
		return cloneCommit(ctx, target, changes[mid:])
	}
	return err
}

// Only a newly created, unpublished clone uses the bounded bulk API.
// SyncWrites remains enabled. Flush waits for the durable transactions, Sync
// flushes the value log, and normal runtime Commit is unchanged.
func cloneFreshBadger(ctx context.Context, source Engine, target *Badger) (TransferProof, error) {
	batch := target.db.NewWriteBatch()
	batch.SetMaxPendingTxns(2)
	defer batch.Cancel()
	proof, err := Walk(ctx, source, func(rows []Record) error {
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := batch.Set(row.Key, row.Value); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return proof, err
	}
	if err = ctx.Err(); err != nil {
		return proof, err
	}
	if err = batch.Flush(); err != nil {
		return proof, err
	}
	if err = target.db.Sync(); err != nil {
		return proof, err
	}
	target.publishReadView()
	return proof, nil
}
