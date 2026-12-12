package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
)

const residentJournalVersion = 8

type residentJournalEntry struct {
	Consumption *residentMailboxCursor `json:"consumption,omitempty"`
	Version     int
	Sequence    uint64
	Changes     []ResidentChange
}
type residentLatest struct {
	Sequence uint64
	Position int
}

func residentJournalKey(sequence uint64) []byte {
	return append([]byte("resident/journal/"), number(sequence)...)
}
func residentLatestKey(id int64) []byte { return identity("resident/latest/", id) }
func decodeResidentJournal(raw []byte) (entry residentJournalEntry, err error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&entry); err != nil {
		return
	}
	if err = decoder.Decode(new(interface{})); err != io.EOF {
		return entry, errors.New("trailing resident journal data")
	}
	if entry.Version != residentJournalVersion || entry.Sequence == 0 || len(entry.Changes) < 1 || len(entry.Changes) > residentMaxChange {
		return entry, errors.New("unsupported resident journal version/bound")
	}
	if c := entry.Consumption; c != nil {
		if len(entry.Changes) != 1 || c.Target != entry.Changes[0].Row.ID || c.Origin != entry.Changes[0].Row.Origin || c.Through <= c.From || c.Through-c.From > 32 || len(c.Policy) != 64 || len(c.PayloadSHA) != 64 {
			return entry, errors.New("invalid resident mailbox journal cursor")
		}
	}
	return entry, nil
}
func writeResidentJournal(e Engine, p *protection.Policy, call residentWrite, sequence uint64) residentCommit {
	result := residentCommit{call: call, sequence: sequence}
	var consumption *residentMailboxCursor
	if call.consumption != nil {
		call.consumption.mailbox.writer.Lock()
		defer call.consumption.mailbox.writer.Unlock()
		copy := call.consumption.cursor
		consumption = &copy
	}
	raw, err := json.Marshal(residentJournalEntry{Version: residentJournalVersion, Sequence: sequence, Changes: call.changes, Consumption: consumption})
	if err != nil {
		result.err = err
		return result
	}
	intent := append([]ResidentChange(nil), call.changes...)
	for i := range intent {
		intent[i].ExpectedRevision = nil
		if intent[i].Origin != nil {
			copy := *intent[i].Origin
			copy.ExpectedRevision = 0
			intent[i].Origin = &copy
		}
	}
	payload, err := json.Marshal(struct {
		Changes     []ResidentChange
		Consumption *residentMailboxCursor
	}{intent, consumption})
	if err != nil {
		result.err = err
		return result
	}
	digest := sha256.Sum256(payload)
	receipt := []byte("resident/receipt/" + familyHash([]byte(call.id)))
	var refs []string
	for _, c := range call.changes {
		refs = append(refs, c.Row.URI)
		if c.Candidate != nil {
			refs = append(refs, c.Candidate.Request.Origin, c.Candidate.Request.ScopeRoot)
		}
	}
	if call.consumption != nil {
		refs = append(refs, call.consumption.references...)
	}
	result.err = p.GuardMany(refs, func() error {
		for _, c := range call.changes {
			if c.Outcome == nil {
				continue
			}
			old, err := e.Get(call.ctx, residentOutcomeKey(c.Outcome.Delivery))
			if err == nil {
				var receipt residentOutcomeReceipt
				if err = json.Unmarshal(old, &receipt); err != nil {
					return err
				}
				if receipt.Digest != c.Outcome.Digest || receipt.URLID != c.Row.ID || receipt.Sequence == 0 {
					return errors.New("resident outcome replay changed payload")
				}
				result.sequence, result.replayed = receipt.Sequence, true
				return nil
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		old, err := e.Get(call.ctx, receipt)
		if err == nil {
			if len(old) != 40 || !bytes.Equal(old[8:], digest[:]) {
				return errors.New("resident replay changed payload")
			}
			result.sequence = binary.BigEndian.Uint64(old[:8])
			if result.sequence == 0 {
				return errors.New("invalid resident receipt sequence")
			}
			result.replayed = true
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		mutations := []Mutation{{Record: Record{residentJournalKey(sequence), raw}}, {Record: Record{receipt, append(number(sequence), digest[:]...)}}}
		seenURLs := map[string]int64{}
		for position, c := range call.changes {
			if c.Origin != nil && c.Origin.ExpectedRevision != call.knownOrigins[c.Origin.Origin] {
				return ErrReadChanged
			}
			if previous, ok := seenURLs[c.Row.URI]; ok && previous != c.Row.ID {
				return errors.New("resident batch assigned conflicting URL identities")
			}
			seenURLs[c.Row.URI] = c.Row.ID
			version, owned := call.knownVersions[c.Row.ID]
			// The request owner is authoritative for active identities and logical
			// revisions. Only a cold-to-active transition needs an exact historical
			// lookup. Reconstructing an owned request from disk here would recreate
			// the database-driven lifecycle this model replaces. Replay receipts are
			// checked first so an old operation does not fail on a newer revision.
			if !owned {
				identity, err := residentIdentityMutations(call.ctx, e, c)
				if err != nil {
					return err
				}
				mutations = append(mutations, identity...)
			}
			if c.ExpectedRevision != nil {
				if !owned {
					data, err := e.Get(call.ctx, residentLatestKey(c.Row.ID))
					if err == nil {
						var latest residentLatest
						if err = json.Unmarshal(data, &latest); err != nil {
							return err
						}
						version = latest.Sequence
					} else if !errors.Is(err, ErrNotFound) {
						return err
					} else {
						version, err = residentStoredRevision(call.ctx, e, c.Row.ID)
						if err != nil {
							return err
						}
					}
				}
				if version != *c.ExpectedRevision {
					return ErrReadChanged
				}
			}
			pointer, err := json.Marshal(residentLatest{sequence, position})
			if err != nil {
				return err
			}
			mutations = append(mutations, Mutation{Record: Record{residentLatestKey(c.Row.ID), pointer}})
			if c.Outcome != nil {
				receipt := *c.Outcome
				receipt.Sequence = sequence
				encoded, err := json.Marshal(receipt)
				if err != nil {
					return err
				}
				mutations = append(mutations, Mutation{Record: Record{residentOutcomeKey(receipt.Delivery), encoded}})
			}
		}
		var mailboxOrigin *residentMailOrigin
		if call.consumption != nil {
			extra, origin, err := call.consumption.mailbox.consumptionMutations(call.ctx, call.id, call.consumption)
			if err != nil {
				return err
			}
			mutations = append(mutations, extra...)
			mailboxOrigin = origin
		}
		if len(mutations) > 128 {
			return errors.New("resident journal exceeds128 durable mutations; split new admissions before submission")
		}
		result.uncertain = true
		err = e.Commit(call.ctx, mutations)
		if err != nil && call.consumption != nil {
			call.consumption.mailbox.failure.Store(&workerStorageFailure{err: err})
		}
		if err == nil && mailboxOrigin != nil {
			call.consumption.mailbox.publishConsumed(*mailboxOrigin)
		}
		return err
	})
	return result
}

// ResidentCurrent carries the exact version used to prepare a mutation. Actor
// commit rechecks that version before publishing the next request/lifecycle
// state. The latest pointer and event are part of the same synchronous batch.
type ResidentCurrent struct {
	Record   CandidateRecord
	Revision uint64
}

func LoadResidentCurrent(ctx context.Context, r Reader, id int64, policy *protection.Policy) (ResidentCurrent, error) {
	if policy == nil {
		return ResidentCurrent{}, errors.New("resident materialization requires protection")
	}
	raw, err := r.Get(ctx, residentLatestKey(id))
	if errors.Is(err, ErrNotFound) {
		record, err := LoadResidentRecord(ctx, r, id, policy)
		if err != nil {
			return ResidentCurrent{}, err
		}
		version, err := residentStoredRevision(ctx, r, id)
		return ResidentCurrent{Record: record, Revision: version}, err
	}
	if err != nil {
		return ResidentCurrent{}, err
	}
	var latest residentLatest
	if err = json.Unmarshal(raw, &latest); err != nil {
		return ResidentCurrent{}, err
	}
	raw, err = r.Get(ctx, residentJournalKey(latest.Sequence))
	if err != nil {
		return ResidentCurrent{}, err
	}
	entry, err := decodeResidentJournal(raw)
	if err != nil {
		return ResidentCurrent{}, err
	}
	if entry.Sequence != latest.Sequence || latest.Position < 0 || latest.Position >= len(entry.Changes) {
		return ResidentCurrent{}, errors.New("resident latest pointer differs from event")
	}
	change := entry.Changes[latest.Position]
	if change.Row.ID != id {
		return ResidentCurrent{}, errors.New("resident latest identity differs from key")
	}
	if change.State == "deleted" {
		return ResidentCurrent{}, ErrNotFound
	}
	if change.Candidate == nil {
		return ResidentCurrent{}, errors.New("resident scheduling-only event lacks request metadata")
	}
	candidate := *change.Candidate
	candidate.Origins = append([]int64(nil), candidate.Origins...)
	candidate.Request.URI = change.Row.URI
	if err = policy.Check(candidate.Request.URI); err != nil {
		return ResidentCurrent{}, err
	}
	for _, source := range []*string{&candidate.Request.Origin, &candidate.Request.ScopeRoot} {
		if *source == "" {
			continue
		}
		if err = policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
			*source = ""
		} else if err != nil {
			return ResidentCurrent{}, err
		}
	}
	return ResidentCurrent{Record: CandidateRecord{ID: id, Candidate: candidate, TrapExcluded: candidate.Terminal == 0 && candidate.State == "pending" && !change.Row.Queued}, Revision: latest.Sequence}, nil
}
func residentMetadataState(c frontiermodel.Candidate) string {
	if c.Terminal != 0 {
		return "terminal"
	}
	return c.State
}

// ReadResidentCurrent refuses engines without committed snapshots. In
// particular Pebble's visible WAL sequence may precede its synchronous wait;
// native callers must not materialize that unconfirmed state.
func ReadResidentCurrent(ctx context.Context, e Engine, id int64, p *protection.Policy) (ResidentCurrent, error) {
	provider, ok := e.(Snapshotter)
	if !ok {
		return ResidentCurrent{}, errors.New("resident request loading requires committed snapshots")
	}
	view, err := provider.ReadView(ctx)
	if err != nil {
		return ResidentCurrent{}, err
	}
	defer view.Close()
	return LoadResidentCurrent(ctx, view, id, p)
}
