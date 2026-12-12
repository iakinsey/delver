package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/site"
)

type CandidateRecord struct {
	ID           int64
	Candidate    frontiermodel.Candidate
	TrapExcluded bool
}

func traversalNumber(n uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	return b[:]
}

// CandidatePending uses the existing traversal keys, including the site prefix
// for host-diverse order. A stable URL ID is distinct from its traversal sequence.
func CandidatePending(record CandidateRecord) (Pending, error) {
	row, err := candidateMetadata(record)
	if err != nil {
		return Pending{}, err
	}
	c := record.Candidate
	c.Request.URI = ""
	row.Payload, err = json.Marshal(c)
	return row, err
}

// The typed model needs ordering and identity, not a JSON-encoded state blob.
func candidateMetadata(record CandidateRecord) (Pending, error) {
	c := record.Candidate
	canonical, err := frontiermodel.Normalize(c.Request.URI, "")
	if err != nil || canonical != c.Request.URI || record.ID <= 0 || c.Sequence <= 0 || c.Request.Depth < 0 || c.Request.Hops < 0 {
		return Pending{}, errors.New("invalid authoritative candidate")
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return Pending{}, err
	}
	class := 0
	if c.Repeated {
		class++
	}
	if c.Request.Attempt > 0 {
		class += 2
	}
	orders := map[string][]byte{}
	if class >= 2 {
		orders["t"] = traversalNumber(uint64(c.Sequence))
	} else {
		orders["b"] = append(traversalNumber(uint64(c.Request.Depth)), traversalNumber(uint64(c.Sequence))...)
		orders["d"] = append(traversalNumber(uint64(2147483647)-uint64(c.Request.Depth)), traversalNumber(uint64(9223372036854775807)-uint64(c.Sequence))...)
		orders["h"] = append(append([]byte(site.Key(canonical)), 0), orders["b"]...)
	}
	return Pending{ID: record.ID, URI: canonical, Origin: u.Scheme + "://" + u.Host, Site: site.Key(canonical), Generation: string(c.Request.FrontierGeneration), Class: class, Queued: c.State == "pending" && c.Terminal == 0 && !record.TrapExcluded, Orders: orders}, nil
}

func CandidateFromPending(p Pending) (CandidateRecord, error) {
	var c frontiermodel.Candidate
	if err := json.Unmarshal(p.Payload, &c); err != nil {
		return CandidateRecord{}, err
	}
	if c.Request.URI != "" && c.Request.URI != p.URI {
		return CandidateRecord{}, errors.New("conflicting candidate URL payload")
	}
	c.Request.URI = p.URI
	if string(c.Request.FrontierGeneration) != p.Generation {
		return CandidateRecord{}, errors.New("conflicting candidate generation")
	}
	return CandidateRecord{ID: p.ID, Candidate: c, TrapExcluded: c.State == "pending" && c.Terminal == 0 && !p.Queued}, nil
}

func CandidateDigest(record CandidateRecord) (string, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:]), nil
}

// CandidateChange guards the complete previous state, not just generation.
// Provenance and better-path changes cannot be overwritten by an old hint.
type CandidateChange struct {
	Before string // "missing" for a reference-only or absent identity
	After  CandidateRecord
}

type collectedCommit struct {
	Engine
	changes   []Mutation
	committed bool
}

func (e *collectedCommit) Commit(_ context.Context, changes []Mutation) error {
	if e.committed {
		return errors.New("multiple commits inside one candidate batch")
	}
	e.committed = true
	e.changes = append([]Mutation(nil), changes...)
	return nil
}

// ApplyCandidateBatch is the KV candidate transaction screen. Exact lookup,
// primary state, affected origin heads and its replay receipt publish in ONE
// synchronous physical-shard commit. It deliberately rejects normalized SQLite
// rather than accidentally using its auxiliary KV table as a different model.
func (l *Lab) ApplyCandidateBatch(ctx context.Context, owner Owner, operation string, changes []CandidateChange, fence func(func() error) error) (bool, error) {
	if operation == "" || len(operation) > 512 || len(changes) == 0 || len(changes) > 128 || fence == nil {
		return false, errors.New("bounded candidate batch, identity and protection fence required")
	}
	l.manifestMu.Lock()
	kind := l.manifest.Engine
	l.manifestMu.Unlock()
	if kind == "sqlite" {
		return false, errors.New("normalized SQLite candidate transaction adapter not implemented")
	}
	changes = append([]CandidateChange(nil), changes...)
	sort.Slice(changes, func(i, j int) bool { return changes[i].After.ID < changes[j].After.ID })
	rows := make([]Pending, len(changes))
	for i, change := range changes {
		if i > 0 && changes[i-1].After.ID == change.After.ID {
			return false, errors.New("duplicate candidate mutation")
		}
		var err error
		rows[i], err = CandidatePending(change.After)
		if err != nil {
			return false, err
		}
		actual, err := l.routeCapturedSite(rows[i].Site)
		if err != nil || actual != owner {
			return false, ErrStaleOwner
		}
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256(raw)
	op := sha256.Sum256([]byte(operation))
	key := []byte("operation/candidate/" + hex.EncodeToString(op[:]))
	replayed := false
	err = fence(func() error {
		return l.WithOwner(owner, func(e Engine) error {
			previous, err := e.Get(ctx, key)
			if err == nil {
				if !bytes.Equal(previous, digest[:]) {
					return errors.New("candidate replay changed payload")
				}
				replayed = true
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			counts, err := readNativeCounts(ctx, e)
			if errors.Is(err, ErrNotFound) {
				if _, migrationErr := e.Get(ctx, []byte("native/count-migration")); migrationErr == nil {
					return errors.New("native count migration incomplete")
				} else if !errors.Is(migrationErr, ErrNotFound) {
					return migrationErr
				}
				states, scanErr := e.Scan(ctx, []byte("state/"), nil, 1)
				if scanErr != nil {
					return scanErr
				}
				if len(states) != 0 {
					return errors.New("native count migration required before mutation")
				}
				counts = NativeCounts{Version: nativeCounterFormat}
			} else if err != nil {
				return err
			}
			siteDeltas := map[string]int64{}
			previousRows := map[int64]CandidateRecord{}
			for _, change := range changes {
				current, err := (HotCold{e}).Load(ctx, change.After.ID)
				if errors.Is(err, ErrNotFound) {
					if change.Before != "missing" {
						return errors.New("candidate state disappeared")
					}
					continue
				}
				if err != nil {
					return err
				}
				record, err := CandidateFromPending(current)
				if err != nil {
					return err
				}
				previousRows[record.ID] = record
				actual, err := CandidateDigest(record)
				if err != nil {
					return err
				}
				if actual != change.Before {
					return errors.New("candidate state changed")
				}
				active := counts.Active
				if err = counts.add(current, -1); err != nil {
					return err
				}
				siteDeltas[current.Site] += counts.Active - active
			}
			for _, row := range rows {
				active := counts.Active
				if err = counts.add(row, 1); err != nil {
					return err
				}
				siteDeltas[row.Site] += counts.Active - active
			}
			collector := &collectedCommit{Engine: e}
			if err := (HotCold{collector}).Apply(ctx, rows); err != nil {
				return err
			}
			countRaw, err := json.Marshal(counts)
			if err != nil {
				return err
			}
			mutations := append(collector.changes, Mutation{Record: Record{key, digest[:]}}, Mutation{Record: Record{[]byte("native/counts"), countRaw}})
			buffer := newBufferedEngine(e)
			if err = buffer.Commit(ctx, mutations); err != nil {
				return err
			}
			for _, change := range changes {
				var before *CandidateRecord
				if old, ok := previousRows[change.After.ID]; ok {
					before = &old
				}
				if err = updateActiveIndex(ctx, buffer, before, &change.After); err != nil {
					return err
				}
				if err = updateDispatchedIndex(ctx, buffer, before, &change.After); err != nil {
					return err
				}
			}
			for canonicalSite, delta := range siteDeltas {
				if err = adjustSiteCount(ctx, buffer, canonicalSite, delta); err != nil {
					return err
				}
			}
			return buffer.Flush(ctx)
		})
	})
	return replayed, err
}
