package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

// RepairMissingTrapFamily is a closed-clone reconciliation primitive for the
// earlier experimental purge that invalidated whole mixed trap families. It
// can restore only an absent family from the verified, currently sanitized
// legacy owner. It never overwrites native observations or runs with workers.
func (l *Lab) RepairMissingTrapFamily(ctx context.Context, source string, row frontier.ReplayDetectorRecord, policy *protection.Policy) (bool, error) {
	if l.workerStarted.Load() || policy == nil || !strings.HasPrefix(row.Key, "trap/family/") || row.ExpiresAt != 0 {
		return false, errors.New("closed verified trap-family reconciliation required")
	}
	l.manifestMu.Lock()
	m := l.manifest
	l.manifestMu.Unlock()
	if source != m.SourceSHA256 {
		return false, errors.New("reconciliation source differs from verified capture")
	}
	for _, activationOwner := range m.Owners {
		if err := l.WithReadView(ctx, activationOwner, func(r Reader) error {
			_, err := r.Get(ctx, []byte("native/detector-activated"))
			if err == nil {
				return errors.New("reconciliation cannot run after native worker activation")
			}
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			return false, err
		}
	}

	if err := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); err != nil {
		return false, err
	}
	owner, err := m.RouteFamily(row.Key)
	if err != nil {
		return false, err
	}
	refs, err := evidenceRecordReferences(row)
	if err != nil {
		return false, err
	}
	repaired := false
	err = policy.GuardMany(refs, func() error {
		clean, err := policy.SanitizePayload(row.Value)
		if err != nil {
			return err
		}
		if !bytes.Equal(clean, row.Value) {
			return protection.ErrBlocked
		}
		return l.WithOwner(owner, func(e Engine) error {
			if _, err := (FamilyParts{e}).header(ctx, familyPrefix(row.Key)); err == nil {
				return nil
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			parts, err := e.Scan(ctx, []byte(familyPrefix(row.Key)+"part/"), nil, 1)
			if err != nil {
				return err
			}
			if len(parts) > 0 {
				return errors.New("absent family has unfinished parts; cleanup required")
			}
			var family trap.Family
			if err = json.Unmarshal(row.Value, &family); err != nil {
				return err
			}
			directory, _ := json.Marshal(row.Key)
			if err = e.Commit(ctx, []Mutation{{Record: Record{familyDirectoryKey(row.Key), directory}}}); err != nil {
				return err
			}
			operation := "policy-reconcile/" + policy.DestinationDigest() + "/" + familyHash(row.Value)
			if _, err = (FamilyParts{e}).ApplyTrap(ctx, row.Key, family, "", operation); err != nil {
				return err
			}
			got, _, err := (FamilyParts{e}).LoadTrap(ctx, row.Key)
			if err != nil {
				return err
			}
			gotRaw, _ := json.Marshal(got)
			wantRaw, _ := json.Marshal(family)
			if !bytes.Equal(gotRaw, wantRaw) {
				return errors.New("reconciled trap evidence changed")
			}
			repaired = true
			return nil
		})
	})
	return repaired, err
}
