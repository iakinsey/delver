package frontiercodec

import (
	"context"
	"errors"
	"strings"
)

const eligibilityGuardPrefix = "native/repeated-eligibility/"
const eligibilityCacheBytes = 1 << 20
const eligibilityCacheEntries = 4096

type eligibilityStatus struct {
	Epoch        string
	MinimumSites int
	Active       bool
}
type eligibilityEntry struct {
	eligibilityStatus
	Version uint64
}

func eligibilityGuard(id string) []byte { return []byte(eligibilityGuardPrefix + id) }
func eligibilityCharge(id string, status eligibilityStatus) int {
	return 512 + 2*len(id) + 2*len(status.Epoch)
}
func (l *Lab) cachedEligibility(id string) (eligibilityEntry, bool) {
	l.eligibilityMu.Lock()
	defer l.eligibilityMu.Unlock()
	entry, ok := l.eligibility[id]
	return entry, ok
}
func (l *Lab) clearEligibility() {
	l.eligibilityMu.Lock()
	defer l.eligibilityMu.Unlock()
	l.eligibility = nil
	l.eligibilityBytes = 0
}
func (l *Lab) eligibilityChanges(id string, status eligibilityStatus) bool {
	entry, ok := l.cachedEligibility(id)
	return !ok || entry.eligibilityStatus != status
}

// Never evict a live entry to cache another family. At the fixed bound, new
// families use the original database path. Semantic replacements own that
// family's eligibility write guard; maintenance clears under exclusive ownership.
func (l *Lab) publishEligibility(updates map[string]eligibilityStatus) {
	if !l.concurrentEvidence.Load() || len(updates) == 0 {
		return
	}
	l.eligibilityMu.Lock()
	defer l.eligibilityMu.Unlock()
	if l.eligibility == nil {
		l.eligibility = map[string]eligibilityEntry{}
	}
	for id, status := range updates {
		previous, found := l.eligibility[id]
		if found && previous.eligibilityStatus == status {
			continue
		}
		charge := eligibilityCharge(id, status)
		oldCharge := 0
		if found {
			oldCharge = eligibilityCharge(id, previous.eligibilityStatus)
		}
		if (!found && len(l.eligibility) >= eligibilityCacheEntries) || l.eligibilityBytes-oldCharge+charge > eligibilityCacheBytes {
			if found {
				delete(l.eligibility, id)
				l.eligibilityBytes -= oldCharge
			}
			continue
		}
		if l.eligibilityVersion == ^uint64(0) {
			if found {
				delete(l.eligibility, id)
				l.eligibilityBytes -= oldCharge
			}
			continue
		}
		l.eligibilityVersion++
		l.eligibility[id] = eligibilityEntry{status, l.eligibilityVersion}
		l.eligibilityBytes += charge - oldCharge
	}
}

func (l *Lab) validatePreparedRead(ctx context.Context, reader Reader, read checkedRead) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if read.GuardVersion != nil {
		return read.GuardVersion.validate(l, read)
	}
	if read.EligibilityVersion != 0 {
		if !strings.HasPrefix(string(read.Key), eligibilityGuardPrefix) {
			return errors.New("invalid eligibility read guard")
		}
		entry, ok := l.cachedEligibility(strings.TrimPrefix(string(read.Key), eligibilityGuardPrefix))
		if !ok || entry.Version != read.EligibilityVersion {
			return ErrReadChanged
		}
		return nil
	}
	return validateCheckedRead(ctx, reader, read)
}

func (t *evidenceTransaction) ReadRepeatedFamilyEligibility(id, epoch string, minimumSites int) (bool, error) {
	if err := t.ctx.Err(); err != nil {
		return false, err
	}
	_, pending := t.families["repeated/family/"+id]
	if prep, ok := t.buffer.Engine.(*evidencePreparation); !pending && ok && prep.lab.concurrentEvidence.Load() {
		entry, seen := prep.eligibilityReads[id]
		if !seen {
			entry, seen = prep.lab.cachedEligibility(id)
			if seen && entry.MinimumSites == minimumSites {
				owner, err := prep.manifest.RouteFamily("repeated/family/" + id)
				if err != nil {
					return false, err
				}
				if err = prep.remember(checkedRead{Owner: owner, Key: eligibilityGuard(id), EligibilityVersion: entry.Version}); err != nil {
					return false, err
				}
				prep.eligibilityReads[id] = entry
			}
		}
		if seen && entry.MinimumSites == minimumSites {
			return entry.Epoch == epoch && entry.Active, nil
		}
	}
	stored, support, exempt, err := t.ReadRepeatedFamilyStatus(id)
	if err != nil {
		return false, err
	}
	return stored == epoch && support >= minimumSites && !exempt, nil
}
