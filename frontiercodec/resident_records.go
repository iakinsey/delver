package frontiercodec

// Cold records are exact identity/request metadata, not the scheduling index.
// Import is startup-only under exclusive physical-shard ownership. Live record
// changes must join the owning actor's journal commit before acknowledgment.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
)

func residentColdVersionKey(id int64) []byte { return identity("resident/cold-version/", id) }
func residentRecordKey(id int64) []byte      { return identity("resident/record/", id) }
func residentExactPrefix(uri string) []byte {
	sum := sha256.Sum256([]byte(uri))
	return append([]byte("resident/exact/"), sum[:]...)
}
func ValidateResidentRecord(row Pending) (frontiermodel.Candidate, error) {
	var candidate frontiermodel.Candidate
	decoder := json.NewDecoder(bytes.NewReader(row.Payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&candidate); err != nil {
		return candidate, fmt.Errorf("unsupported cold candidate metadata: %w", err)
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return candidate, errors.New("trailing cold candidate metadata")
	}
	canonical, err := frontiermodel.Normalize(row.URI, "")
	if err != nil || canonical != row.URI || row.ID <= 0 {
		return candidate, errors.New("invalid cold URL identity")
	}
	if candidate.Request.URI != "" && candidate.Request.URI != row.URI {
		return candidate, errors.New("cold request identity mismatch")
	}
	candidate.Request.URI = row.URI
	record, err := CandidateFromPending(row)
	if err != nil {
		return candidate, err
	}
	derived, err := CandidatePending(record)
	if err != nil {
		return candidate, err
	}
	if derived.Site != row.Site || derived.Origin != row.Origin || derived.Class != row.Class || derived.Generation != row.Generation || !equalOrders(derived.Orders, row.Orders) || row.Queued && !derived.Queued {
		return candidate, errors.New("cold metadata differs from authoritative traversal/identity")
	}
	return candidate, nil
}

// ImportResidentRecords never deletes or overwrites a different identity. Exact
// collisions are resolved against the full stored URL. The immutable operation
// receipt joins at most126 record/index writes in one synchronous transaction.
func ImportResidentRecords(ctx context.Context, e Engine, operation string, rows []Pending, policy *protection.Policy) error {
	if e == nil || policy == nil || operation == "" || len(rows) < 1 || len(rows) > 63 {
		return errorsLimit
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	receipt := []byte("resident/import/" + familyHash([]byte(operation)))
	if old, err := e.Get(ctx, receipt); err == nil {
		if !bytes.Equal(old, digest[:]) {
			return errors.New("cold import replay changed")
		}
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	var refs []string
	var mutations []Mutation
	seen := map[int64]string{}
	seenURLs := map[string]int64{}
	policyDigest := policy.DestinationDigest()
	for _, row := range rows {
		candidate, err := ValidateResidentRecord(row)
		if err != nil {
			return err
		}
		if _, ok := seen[row.ID]; ok {
			return errors.New("duplicate cold import identity")
		}
		if previous, ok := seenURLs[row.URI]; ok && previous != row.ID {
			return errors.New("cold import URL has conflicting identities")
		}
		seen[row.ID] = row.URI
		seenURLs[row.URI] = row.ID
		sanitized := false
		for _, source := range []*string{&candidate.Request.Origin, &candidate.Request.ScopeRoot} {
			if *source == "" {
				continue
			}
			if err = policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
				*source = ""
				sanitized = true
			} else if err != nil {
				return err
			}
		}
		if sanitized {
			candidate.Request.URI = ""
			row.Payload, err = json.Marshal(candidate)
			if err != nil {
				return err
			}
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		refs = append(refs, row.URI, candidate.Request.Origin, candidate.Request.ScopeRoot)
		key := residentRecordKey(row.ID)
		if old, err := e.Get(ctx, key); err == nil {
			var previous Pending
			if err = json.Unmarshal(old, &previous); err != nil {
				return err
			}
			if previous.URI != row.URI {
				return errors.New("cold import remapped stable identity")
			}
			if !bytes.Equal(old, encoded) {
				return errors.New("cold import attempted to overwrite changed state")
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		prefix := residentExactPrefix(row.URI)
		// SHA collisions must never merge distinct URLs or silently discard work.
		var after []byte
		for {
			found, err := e.Scan(ctx, prefix, after, 128)
			if err != nil {
				return err
			}
			for _, entry := range found {
				if len(entry.Key) != len(prefix)+8 {
					return errors.New("invalid cold exact identity")
				}
				stored, err := e.Get(ctx, append([]byte("resident/record/"), entry.Key[len(prefix):]...))
				if err != nil {
					return err
				}
				var other Pending
				if err = json.Unmarshal(stored, &other); err != nil {
					return err
				}
				if other.URI == row.URI && other.ID != row.ID {
					return errors.New("cold URL has conflicting identities")
				}
				after = bytes.Clone(entry.Key)
			}
			if len(found) < 128 {
				break
			}
		}
		mutations = append(mutations, Mutation{Record: Record{key, encoded}}, Mutation{Record: Record{append(prefix, number(uint64(row.ID))...), nil}})
	}
	mutations = append(mutations, Mutation{Record: Record{receipt, digest[:]}})
	return policy.GuardMany(refs, func() error {
		return policy.GuardDestinationDigest(policyDigest, func() error { return e.Commit(ctx, mutations) })
	})
}

// LoadResidentRecord reads one metadata record from a committed view. It does
// not grant dispatch permission; existing reserve, redirect and HTTP gates must
// recheck current protection. Resident selection does not call this method.
func LoadResidentRecord(ctx context.Context, reader Reader, id int64, policy *protection.Policy) (CandidateRecord, error) {
	if policy == nil {
		return CandidateRecord{}, errors.New("cold load requires protection")
	}
	raw, err := reader.Get(ctx, residentRecordKey(id))
	if err != nil {
		return CandidateRecord{}, err
	}
	var row Pending
	if err = json.Unmarshal(raw, &row); err != nil {
		return CandidateRecord{}, err
	}
	if row.ID != id {
		return CandidateRecord{}, errors.New("cold record identity differs from key")
	}
	if _, err = ValidateResidentRecord(row); err != nil {
		return CandidateRecord{}, err
	}
	record, err := CandidateFromPending(row)
	if err != nil {
		return CandidateRecord{}, err
	}
	if err = policy.Check(record.Candidate.Request.URI); err != nil {
		return CandidateRecord{}, err
	}
	for _, source := range []*string{&record.Candidate.Request.Origin, &record.Candidate.Request.ScopeRoot} {
		if *source == "" {
			continue
		}
		if err = policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
			*source = ""
		} else if err != nil {
			return CandidateRecord{}, err
		}
	}
	return record, nil
}

// residentIdentityMutations binds newly admitted URLs and stable IDs in the
// same commit as their first journal event. Later lifecycle events cannot
// repoint an ID or introduce another ID for the same canonical URL.
func residentIdentityMutations(ctx context.Context, e Engine, c ResidentChange) ([]Mutation, error) {
	if c.Candidate == nil {
		return nil, nil
	} // scheduling-only primitive fixtures
	old, err := e.Get(ctx, residentRecordKey(c.Row.ID))
	if err == nil {
		var row Pending
		if err = json.Unmarshal(old, &row); err != nil {
			return nil, err
		}
		if row.URI != c.Row.URI {
			return nil, errors.New("resident event remapped stable URL identity")
		}
		return nil, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	prefix := residentExactPrefix(c.Row.URI)
	var after []byte
	for {
		rows, err := e.Scan(ctx, prefix, after, 128)
		if err != nil {
			return nil, err
		}
		for _, entry := range rows {
			if len(entry.Key) != len(prefix)+8 {
				return nil, errors.New("invalid resident exact identity")
			}
			raw, err := e.Get(ctx, append([]byte("resident/record/"), entry.Key[len(prefix):]...))
			if err != nil {
				return nil, err
			}
			var row Pending
			if err = json.Unmarshal(raw, &row); err != nil {
				return nil, err
			}
			if row.URI == c.Row.URI && row.ID != c.Row.ID {
				return nil, errors.New("resident URL already has a stable identity")
			}
			after = bytes.Clone(entry.Key)
		}
		if len(rows) < 128 {
			break
		}
	}
	row := c.Row
	candidate := *c.Candidate
	candidate.Request.URI = ""
	row.Payload, err = json.Marshal(candidate)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	return []Mutation{{Record: Record{residentRecordKey(row.ID), encoded}}, {Record: Record{append(prefix, number(uint64(row.ID))...), nil}}}, nil
}
