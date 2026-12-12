package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

const detectorImportMarker = "native/evidence-import-state"

func canonicalEvidence(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value interface{}
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing evidence data")
	}
	return json.Marshal(value)
}
func evidenceRecordReferences(row frontier.ReplayDetectorRecord) ([]string, error) {
	refs := map[string]bool{}
	add := func(raw string) bool {
		if normalized, err := protection.NormalizeDestination(raw); err == nil {
			refs[normalized] = true
		}
		return false
	}
	for _, part := range strings.Split(row.Key, "/") {
		if strings.Contains(part, ".") || net.ParseIP(part) != nil {
			add(site.HTTPURL(part))
		}
	}
	if _, _, err := protection.SanitizeJSON(row.Value, add); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out, nil
}

// ImportDetectorPage is an offline conversion primitive. It leaves a durable
// import marker that the ordinary legacy-evidence worker adapter refuses to
// open. Stable input and operation identities make retrying an interrupted page
// idempotent. No runtime may activate until complete migration verification.
func (l *Lab) ImportDetectorPage(ctx context.Context, source string, rows []frontier.ReplayDetectorRecord, policy *protection.Policy) error {
	if source == "" || policy == nil || len(rows) < 1 || len(rows) > 128 {
		return errors.New("verified source, current protection and 1–128 records required")
	}
	if l.workerStarted.Load() {
		return errors.New("offline detector conversion cannot run with workers")
	}
	l.manifestMu.Lock()
	m := l.manifest
	l.manifestMu.Unlock()
	if source != m.SourceSHA256 {
		return errors.New("detector conversion source differs from verified capture")
	}
	// The strict legacy manifest decoder rejects this field before opening its
	// worker adapter. A clone cannot accidentally resume with the old selector
	// after receiving partially converted detector state.
	if m.DetectorFormat == 0 {
		l.manifestMu.Lock()
		next := l.manifest
		next.DetectorFormat = 1
		err := WriteManifest(l.root, next)
		if err == nil {
			l.setManifestLocked(next)
			m = next
		}
		l.manifestMu.Unlock()
		if err != nil {
			l.fenced.Store(true)
			return err
		}
	}

	marker, _ := json.Marshal(struct {
		Source string
		Format int
	}{source, 1})
	if err := l.WithOwner(m.Owners[0], func(e Engine) error {
		old, err := e.Get(ctx, []byte(detectorImportMarker))
		if err == nil {
			if !bytes.Equal(old, marker) {
				return errors.New("detector import source changed")
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		return e.Commit(ctx, []Mutation{{Record: Record{[]byte(detectorImportMarker), marker}}})
	}); err != nil {
		return err
	}
	prep := l.prepareEvidence(m.Owners[0])
	defer prep.Close()

	groups := map[int][]frontier.ReplayDetectorRecord{}
	for _, row := range rows {
		if row.ExpiresAt != 0 {
			return errors.New("native detector TTL migration is not yet supported")
		}
		if err := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); err != nil {
			return err
		}
		if !evidenceFamily(row.Key) {
			owner, err := prep.route([]byte(row.Key))
			if err != nil {
				return err
			}
			groups[owner.Shard] = append(groups[owner.Shard], row)
			continue
		}
		refs, err := evidenceRecordReferences(row)
		if err != nil {
			return err
		}
		owner, err := m.RouteFamily(row.Key)
		if err != nil {
			return err
		}
		err = policy.GuardMany(refs, func() error {
			clean, err := policy.SanitizePayload(row.Value)
			if err != nil {
				return err
			}
			if !bytes.Equal(clean, row.Value) {
				return protection.ErrBlocked
			}
			return l.WithOwner(owner, func(e Engine) error {
				// Publish attribution before any large, multi-batch preparation.
				// A crash before header publication must still leave cleanup able
				// to find and retire its recorded preparation parts.
				directory, err := json.Marshal(row.Key)
				if err != nil {
					return err
				}
				if err = e.Commit(ctx, []Mutation{{Record: Record{familyDirectoryKey(row.Key), directory}}}); err != nil {
					return err
				}
				operation := "import/" + source + "/" + familyHash([]byte(row.Key))
				if strings.HasPrefix(row.Key, "trap/family/") {
					var family trap.Family
					if err = json.Unmarshal(row.Value, &family); err != nil {
						return err
					}
					_, err = (FamilyParts{e}).ApplyTrap(ctx, row.Key, family, "", operation)
				} else {
					_, err = (FamilyParts{e}).Apply(ctx, row.Key, row.Value, "", operation)
				}
				if err != nil {
					return err
				}
				raw, _, err := (FamilyParts{e}).Load(ctx, row.Key)
				if err != nil {
					return err
				}
				want, err := canonicalEvidence(row.Value)
				if err != nil {
					return err
				}
				got, err := canonicalEvidence(raw)
				if err != nil {
					return err
				}
				if !bytes.Equal(want, got) {
					return errors.New("detector family conversion changed logical state")
				}
				return nil
			})
		})
		if err != nil {
			return fmt.Errorf("detector import: %w", err)
		}
	}
	owners := make([]int, 0, len(groups))
	for id := range groups {
		owners = append(owners, id)
	}
	sort.Ints(owners)
	for _, id := range owners {
		group := groups[id]
		refs := []string{}
		for _, row := range group {
			r, err := evidenceRecordReferences(row)
			if err != nil {
				return err
			}
			refs = append(refs, r...)
		}
		err := policy.GuardMany(refs, func() error {
			changes := make([]Mutation, 0, len(group))
			for _, row := range group {
				clean, err := policy.SanitizePayload(row.Value)
				if err != nil {
					return err
				}
				if !bytes.Equal(clean, row.Value) {
					return protection.ErrBlocked
				}
				changes = append(changes, Mutation{Record: Record{[]byte(row.Key), row.Value}})
			}
			return l.WithOwner(m.Owners[id], func(e Engine) error {
				if err := e.Commit(ctx, changes); err != nil {
					return err
				}
				for _, row := range group {
					got, err := e.Get(ctx, []byte(row.Key))
					if err != nil {
						return err
					}
					if !bytes.Equal(got, row.Value) {
						return errors.New("detector metadata conversion changed bytes")
					}
				}
				return nil
			})
		})
		if err != nil {
			return fmt.Errorf("detector import: %w", err)
		}
	}
	return nil
}
