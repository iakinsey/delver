package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/site"
	"net/url"
)

const nativeCounterFormat = 5

// NativeCounts describes current authoritative rows, not lifetime attempts or
// historical report counts. Historical counters require their captured ledger.
type NativeCounts struct {
	Version     int    `json:"version"`
	Retained    int64  `json:"retained"`
	Active      int64  `json:"active"`
	Pending     int64  `json:"pending"`
	Reserved    int64  `json:"reserved"`
	Dispatched  int64  `json:"dispatched"`
	RetryWait   int64  `json:"retry_wait"`
	Parked      int64  `json:"parked"`
	Terminal    int64  `json:"terminal"`
	MaxSequence uint64 `json:"max_sequence"`
}

func (c *NativeCounts) add(row Pending, sign int64) error {
	var payload struct {
		State    string `json:"state"`
		Terminal int64  `json:"terminal"`
		Sequence int64  `json:"sequence"`
	}
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		return err
	}
	return c.addState(payload.State, payload.Terminal, payload.Sequence, sign)
}

func (c *NativeCounts) addState(state string, terminal, sequence, sign int64) error {
	c.Retained += sign
	if sign > 0 && sequence > 0 && uint64(sequence) > c.MaxSequence {
		c.MaxSequence = uint64(sequence)
	}
	if terminal != 0 {
		c.Terminal += sign
		return nil
	}
	switch state {
	case "pending":
		c.Pending += sign
		c.Active += sign
	case "reserved":
		c.Reserved += sign
		c.Active += sign
	case "dispatched":
		c.Dispatched += sign
		c.Active += sign
	case "retry_wait":
		c.RetryWait += sign
		c.Active += sign
	case "trap_parked":
		c.Parked += sign
	case "dedup", "excluded", "completed", "failed":
	default:
		return errors.New("unsupported authoritative candidate state")
	}
	return nil
}

func readNativeCounts(ctx context.Context, r Reader) (NativeCounts, error) {
	if _, err := r.Get(ctx, []byte(recoveryResetKey)); err == nil {
		return NativeCounts{}, errors.New("native recovery-index reset is incomplete")
	} else if !errors.Is(err, ErrNotFound) {
		return NativeCounts{}, err
	}
	raw, err := r.Get(ctx, []byte("native/counts"))
	if err != nil {
		return NativeCounts{}, err
	}
	var counts NativeCounts
	if err = json.Unmarshal(raw, &counts); err != nil {
		return counts, err
	}
	if counts.Version != nativeCounterFormat {
		return counts, errors.New("unsupported native counter format")
	}
	return counts, nil
}

type nativeCountProgress struct {
	After  []byte       `json:"after"`
	Counts NativeCounts `json:"counts"`
}

func siteCountKey(site string) []byte { return []byte("native/site-active/" + site) }
func readSiteCount(ctx context.Context, r Reader, site string) (int64, error) {
	raw, err := r.Get(ctx, siteCountKey(site))
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	err = json.Unmarshal(raw, &n)
	if n < 0 {
		return 0, errors.New("negative native site count")
	}
	return n, err
}
func adjustSiteCount(ctx context.Context, b *bufferedEngine, site string, delta int64) error {
	if delta == 0 {
		return nil
	}
	n, err := readSiteCount(ctx, b, site)
	if err != nil {
		return err
	}
	n += delta
	if n < 0 {
		return errors.New("native site count underflow")
	}
	if n == 0 {
		return b.Commit(ctx, []Mutation{{Record: Record{Key: siteCountKey(site)}, Delete: true}})
	}
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return b.Commit(ctx, []Mutation{{Record: Record{siteCountKey(site), raw}}})
}

// RebuildNativeCounts is an explicit OFFLINE preparation/migration operation.
// It scans primary states once, in bounded restartable 128-row commits. Selection
// and ordinary startup never call it. Native writes must remain disabled until
// every shard is ready; generic laboratory mutation benchmarks must be stopped.
func (l *Lab) RebuildNativeCounts(ctx context.Context, owner Owner, progress func(NativeCounts)) error {
	l.manifestMu.Lock()
	kind := l.manifest.Engine
	l.manifestMu.Unlock()
	if kind == "sqlite" {
		return errors.New("normalized SQLite count migration not implemented")
	}
	for {
		finished := false
		var current NativeCounts
		err := l.WithOwner(owner, func(e Engine) error {
			if existing, err := readNativeCounts(ctx, e); err == nil {
				current = existing
				finished = true
				return nil
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			p := nativeCountProgress{Counts: NativeCounts{Version: nativeCounterFormat}}
			raw, err := e.Get(ctx, []byte("native/count-migration"))
			if err == nil {
				if err = json.Unmarshal(raw, &p); err != nil {
					return err
				}
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if p.Counts.Version != nativeCounterFormat || len(p.After) > 0 && !bytes.HasPrefix(p.After, []byte("state/")) {
				return errors.New("invalid native count migration cursor")
			}
			rows, err := e.Scan(ctx, []byte("state/"), p.After, 128)
			if err != nil {
				return err
			}
			buffer := newBufferedEngine(e)
			for _, record := range rows {
				var row Pending
				if err = json.Unmarshal(record.Value, &row); err != nil {
					return err
				}
				if row.ID <= 0 || !bytes.Equal(record.Key, identity("state/", row.ID)) {
					return errors.New("invalid authoritative state identity")
				}
				beforeActive := p.Counts.Active
				if err = p.Counts.add(row, 1); err != nil {
					return err
				}
				candidate, err := CandidateFromPending(row)
				if err != nil {
					return err
				}
				if p.Counts.Active != beforeActive || candidate.Candidate.Terminal == 0 && candidate.Candidate.State == "trap_parked" {
					raw, err := e.Get(ctx, identity("url/", row.ID))
					if err != nil {
						return err
					}
					var fixed coldIdentity
					if err = json.Unmarshal(raw, &fixed); err != nil {
						return err
					}
					if fixed.Site == "" {
						return errors.New("active identity has no canonical site")
					}
					candidate.Candidate.Request.URI = fixed.URI
					if p.Counts.Active != beforeActive {
						if err = adjustSiteCount(ctx, buffer, fixed.Site, 1); err != nil {
							return err
						}
					}
				}
				if err = updateActiveIndex(ctx, buffer, nil, &candidate); err != nil {
					return err
				}
				if err = updateDispatchedIndex(ctx, buffer, nil, &candidate); err != nil {
					return err
				}
				if candidate.Candidate.Terminal == 0 && (candidate.Candidate.State == "reserved" || candidate.Candidate.State == "retry_wait" || candidate.Candidate.State == "trap_parked") {
					u, err := url.Parse(candidate.Candidate.Request.URI)
					if err != nil {
						return err
					}
					key := reservedKey(candidate.Candidate, candidate.ID)
					if candidate.Candidate.State == "trap_parked" {
						key = parkedKey(candidate.Candidate, candidate.ID)
					}
					order := number(uint64(candidate.Candidate.Sequence))
					if candidate.Candidate.State == "retry_wait" {
						if candidate.Candidate.NextAttempt <= 0 {
							return errors.New("captured retry missing eligibility time")
						}
						key = retryStateKey(candidate.Candidate.NextAttempt, candidate.ID)
						order = number(uint64(candidate.Candidate.NextAttempt))
					}
					raw, err := json.Marshal(Head{ID: candidate.ID, Origin: u.Scheme + "://" + u.Host, Site: site.Key(candidate.Candidate.Request.URI), Order: order})
					if err != nil {
						return err
					}
					if err = buffer.Commit(ctx, []Mutation{{Record: Record{key, raw}}}); err != nil {
						return err
					}
				}

				p.After = append(p.After[:0], record.Key...)
			}
			current = p.Counts
			if len(rows) < 128 {
				raw, err = json.Marshal(p.Counts)
				if err != nil {
					return err
				}
				finished = true
				if err = buffer.Commit(ctx, []Mutation{{Record: Record{[]byte("native/counts"), raw}}, {Record: Record{[]byte(dispatchedReadyKey), []byte("1")}}, {Record: Record{Key: []byte("native/count-migration")}, Delete: true}}); err != nil {
					return err
				}
				return buffer.Flush(ctx)
			}
			raw, err = json.Marshal(p)
			if err != nil {
				return err
			}
			if err = buffer.Commit(ctx, []Mutation{{Record: Record{[]byte("native/count-migration"), raw}}}); err != nil {
				return err
			}
			return buffer.Flush(ctx)
		})
		if err != nil {
			return err
		}
		if progress != nil {
			progress(current)
		}
		if finished {
			return nil
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	}
}

func (l *Lab) NativeCountSnapshot(ctx context.Context) ([]NativeCounts, error) {
	l.manifestMu.Lock()
	owners := append([]Owner(nil), l.manifest.Owners...)
	kind := l.manifest.Engine
	l.manifestMu.Unlock()
	if kind == "sqlite" {
		return nil, errors.New("normalized SQLite native counters not implemented")
	}
	counts := make([]NativeCounts, len(owners))
	for i, owner := range owners {
		if err := l.WithReadView(ctx, owner, func(r Reader) error { var err error; counts[i], err = readNativeCounts(ctx, r); return err }); err != nil {
			return nil, err
		}
	}
	return counts, nil
}
