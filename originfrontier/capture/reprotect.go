package capture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

type Reprotection struct {
	PreviousDigest, ProtectionDigest                                         string
	DroppedActive, RewrittenActive, DroppedHistorySites, DroppedFingerprints int
	BeforePendingHash, AfterPendingHash                                      string
}

// ReprotectProjection advances a PRIVATE INITIAL capture's safety generation.
// It never opens production storage, changes its source files, or edits native
// runtime checkpoints. Exact-history hints for affected sites are invalidated;
// all unrelated eligible work and its ordering metadata remain intact.
func ReprotectProjection(ctx context.Context, input, expected, output string, spec Spec, oldDigest string, policy *protection.Policy) (Counts, Reprotection, error) {
	var proof Reprotection
	if policy == nil {
		return Counts{}, proof, errors.New("current replay policy required")
	}
	if _, e := os.Lstat(output); !os.IsNotExist(e) {
		return Counts{}, proof, errors.New("fresh projection destination required")
	}
	p, e := readProjection(ctx, input, expected, spec, oldDigest)
	if e != nil {
		return Counts{}, proof, e
	}
	proof.PreviousDigest, proof.ProtectionDigest = oldDigest, policy.RecoveryPolicy().Digest
	initialActive := 0
	for _, owner := range p.Owners {
		initialActive += len(owner.Pending)
	}
	if initialActive != p.Counts.Active {
		return Counts{}, proof, errors.New("captured active count mismatch")
	}
	proof.BeforePendingHash = pendingProjectionHash(p.Owners)
	invalidHistory := map[string]bool{}
	destinations := policy.RecoveryPolicy()
	for _, target := range destinations.Targets {
		invalidHistory[site.Key(site.HTTPURL(target.Site))] = true
	}
	for _, entry := range destinations.Entries {
		raw := entry.Value
		if entry.Domain {
			raw = site.HTTPURL(raw)
		}
		invalidHistory[site.Key(raw)] = true
	}
	active := 0
	for i := range p.Owners {
		if e = ctx.Err(); e != nil {
			return Counts{}, proof, e
		}
		owner := &p.Owners[i]
		if owner.History != nil {
			return Counts{}, proof, errors.New("native bounded-history checkpoints require native cleanup")
		}
		kept := make([]next.Work, 0, len(owner.Pending))
		for _, work := range owner.Pending {
			clean, drop, changed, e := next.SanitizeCapturedWork(work, policy)
			if e != nil {
				return Counts{}, proof, e
			}
			if drop {
				proof.DroppedActive++
				continue
			}
			if changed {
				proof.RewrittenActive++
			}
			kept = append(kept, clean)
		}
		owner.Pending = kept
		active += len(kept)
		for canonical, hashes := range owner.Seen {
			if invalidHistory[canonical] {
				delete(owner.Seen, canonical)
				proof.DroppedHistorySites++
				proof.DroppedFingerprints += len(hashes)
			}
		}
	}
	p.Counts.Active = active
	p.ProtectionDigest = proof.ProtectionDigest
	proof.AfterPendingHash = pendingProjectionHash(p.Owners)
	if policy.DestinationDigest() != proof.ProtectionDigest {
		return Counts{}, proof, errors.New("replay policy changed during projection refresh")
	}
	if e = writeProjectionFile(ctx, output, p); e != nil {
		return Counts{}, proof, e
	}
	return p.Counts, proof, nil
}

func pendingProjectionHash(owners []next.WarmState) string {
	var records [][32]byte
	for _, owner := range owners {
		for _, work := range owner.Pending {
			raw, _ := json.Marshal(work)
			records = append(records, sha256.Sum256(raw))
		}
	}
	sort.Slice(records, func(i, j int) bool { return bytes.Compare(records[i][:], records[j][:]) < 0 })
	h := sha256.New()
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], uint64(len(records)))
	h.Write(count[:])
	for _, record := range records {
		h.Write(record[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}
