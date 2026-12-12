package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
)

var repeatedFrameRollbackKey = []byte("native/repeated-frame-rollback")

func repeatedFrameRollbackCursor(shard int) []byte {
	return []byte(fmt.Sprintf("native/repeated-frame-rollback-cursor/%02d", shard))
}

// RollbackRepeatedFrames projects CURRENT family state back into legacy parts,
// including observations committed after activation. It never restores an old
// database snapshot. Workers must be closed; the cursor and marker make a
// cancelled projection resumable. The older format is published only last.
func (l *Lab) RollbackRepeatedFrames(ctx context.Context, policy *protection.Policy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if policy == nil || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("frame rollback requires protected exclusive startup ownership and recovered intents")
	}
	l.manifestMu.Lock()
	m := l.manifestViewLocked()
	l.manifestMu.Unlock()
	coordinator := m.Owners[0]
	if err := l.WithOwner(coordinator, func(e Engine) error {
		return e.Commit(ctx, []Mutation{{Record: Record{repeatedFrameRollbackKey, []byte("legacy-parts-v6")}}})
	}); err != nil {
		return err
	}
	for _, owner := range m.Owners {
		var cursor []byte
		if err := l.WithReadView(ctx, owner, func(r Reader) error {
			var err error
			cursor, err = r.Get(ctx, repeatedFrameRollbackCursor(owner.Shard))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			var directories []Record
			if err := l.WithReadView(ctx, owner, func(r Reader) error {
				var err error
				directories, err = r.Scan(ctx, []byte("native/family-directory/"), cursor, 128)
				return err
			}); err != nil {
				return err
			}
			for _, directory := range directories {
				if err := ctx.Err(); err != nil {
					return err
				}
				var key string
				if err := json.Unmarshal(directory.Value, &key); err != nil {
					return err
				}
				if !evidenceFamily(key) || !bytes.Equal(directory.Key, familyDirectoryKey(key)) {
					return errors.New("invalid rollback family directory")
				}
				var refs []string
				var pinnedDigest string
				var pinnedFrame bool
				err := l.WithReadView(ctx, owner, func(r Reader) error {
					head, err := (FamilyParts{evidenceReaderEngine{r}}).header(ctx, familyPrefix(key))
					if errors.Is(err, ErrNotFound) {
						return nil
					}
					if err != nil {
						return err
					}
					pinnedDigest, pinnedFrame = head.Digest, head.Frame
					if !head.Frame {
						return nil
					}
					f, _, err := (repeatedFramesStore{evidenceReaderEngine{r}}).Load(ctx, key)
					if err != nil {
						return err
					}
					repeatedFrameReferences(f, func(raw string) bool {
						if uri, e := protection.NormalizeDestination(raw); e == nil {
							refs = append(refs, uri)
						}
						return false
					})
					return nil
				})
				if err != nil {
					return err
				}
				err = policy.GuardMany(refs, func() error {
					return l.WithOwner(owner, func(e Engine) error {
						storage := FamilyParts{e}
						head, err := storage.header(ctx, familyPrefix(key))
						if err != nil && !errors.Is(err, ErrNotFound) {
							return err
						}
						if head.Digest != pinnedDigest || head.Frame != pinnedFrame {
							return ErrReadChanged
						}
						if head.Frame {
							f, digest, err := (repeatedFramesStore{e}).Load(ctx, key)
							if err != nil {
								return err
							}
							raw, err := json.Marshal(f)
							if err != nil {
								return err
							}
							next, parts, err := splitFamily(raw)
							if err != nil {
								return err
							}
							if _, err = storage.applyPreparedMode(ctx, key, next, parts, digest, "reverse-frame/"+digest, true); err != nil {
								return err
							}
						}
						prefix := familyPrefix(key)
						return e.Commit(ctx, []Mutation{{Record: Record{Key: []byte(prefix + "compact-repeated")}, Delete: true}, {Record: Record{Key: []byte(prefix + "compact-match")}, Delete: true}, {Record: Record{Key: []byte(prefix + "compact-status")}, Delete: true}, {Record: Record{repeatedFrameRollbackCursor(owner.Shard), directory.Key}}})
					})
				})
				if err != nil {
					return err
				}
				cursor = append(cursor[:0], directory.Key...)
			}
			if len(directories) < 128 {
				break
			}
		}
	}
	// Recheck the complete directory at the publication boundary. No unfinished
	// framed owner is allowed to be hidden behind a legacy manifest.
	for _, owner := range m.Owners {
		var after []byte
		for {
			var rows []Record
			err := l.WithReadView(ctx, owner, func(r Reader) error {
				var err error
				rows, err = r.Scan(ctx, []byte("native/family-directory/"), after, 128)
				if err != nil {
					return err
				}
				for _, row := range rows {
					var key string
					if err = json.Unmarshal(row.Value, &key); err != nil {
						return err
					}
					head, err := (FamilyParts{evidenceReaderEngine{r}}).header(ctx, familyPrefix(key))
					if errors.Is(err, ErrNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					if head.Frame {
						return errors.New("framed family remains at rollback boundary")
					}
					for _, suffix := range []string{"compact-repeated", "compact-match", "compact-status"} {
						if _, err = r.Get(ctx, []byte(familyPrefix(key)+suffix)); !errors.Is(err, ErrNotFound) {
							if err != nil {
								return err
							}
							return errors.New("unsupported frame copy remains at rollback boundary")
						}
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if len(rows) < 128 {
				break
			}
			after = append(after[:0], rows[len(rows)-1].Key...)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.manifestMu.Lock()
	next := l.manifest
	next.Version = 6
	next.RepeatedFrames = false
	err := WriteManifest(l.root, next)
	if err == nil {
		l.setManifestLocked(next)
		l.repeatedFrames.Store(false)
	}
	l.manifestMu.Unlock()
	if err != nil {
		return err
	}
	for _, owner := range m.Owners {
		rows := []Mutation{{Record: Record{Key: repeatedFrameRollbackCursor(owner.Shard)}, Delete: true}}
		if owner.Shard == coordinator.Shard {
			rows = append(rows, Mutation{Record: Record{Key: repeatedFrameRollbackKey}, Delete: true})
		}
		if err = l.WithOwner(owner, func(e Engine) error { return e.Commit(ctx, rows) }); err != nil {
			return err
		}
	}
	return nil
}
