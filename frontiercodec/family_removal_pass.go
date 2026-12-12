package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

// CompactFamilyRemovalPass advances an already durable target. Target
// selection and head/index invalidation must commit before calling this helper.
// Physical removal and its cursor belong in one existing owner transaction.
type CompactFamilyRemovalPass struct {
	Mutations []Mutation
	Scanned   int
	Complete  bool
}

type CompactFamilyRemovalTarget struct {
	JobKey    []byte
	Mutations []Mutation
}

// PrepareCompactFamilyRemovalTarget persists a caller-selected target and
// invalidates its readable heads before physical deletion. It does not select
// additional families or commit. A missing trap header requires the signature
// already captured by the selecting operation; never guess it from a hostname.
func PrepareCompactFamilyRemovalTarget(ctx context.Context, reader Reader, key, expected string, signature []uint64) (CompactFamilyRemovalTarget, error) {
	if reader == nil || !evidenceFamily(key) {
		return CompactFamilyRemovalTarget{}, errors.New("family target and pinned reader required")
	}
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	out := CompactFamilyRemovalTarget{JobKey: []byte("native/family-cleanup/" + familyHash([]byte(key)))}
	if raw, err := reader.Get(ctx, out.JobKey); err == nil {
		var existing familyCleanup
		if err := json.Unmarshal(raw, &existing); err != nil {
			return CompactFamilyRemovalTarget{}, err
		}
		if existing.Key != key {
			return CompactFamilyRemovalTarget{}, errors.New("family cleanup target changed")
		}
		if existing.Generation != "" && expected != "" && existing.Generation != expected {
			return CompactFamilyRemovalTarget{}, ErrReadChanged
		}
		return out, nil
	} else if !errors.Is(err, ErrNotFound) {
		return CompactFamilyRemovalTarget{}, err
	}
	directory, err := reader.Get(ctx, familyDirectoryKey(key))
	if errors.Is(err, ErrNotFound) {
		rows, err := reader.Scan(ctx, []byte(familyPrefix(key)), nil, 1)
		if err != nil {
			return CompactFamilyRemovalTarget{}, err
		}
		retired, err := reader.Scan(ctx, familyRetiredPrefix(key), nil, 1)
		if err != nil {
			return CompactFamilyRemovalTarget{}, err
		}
		if len(rows)+len(retired) != 0 {
			return CompactFamilyRemovalTarget{}, errors.New("family parts lack attributable directory")
		}
		return out, nil
	}
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	var recorded string
	if err := json.Unmarshal(directory, &recorded); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if recorded != key {
		return CompactFamilyRemovalTarget{}, errors.New("family directory changed")
	}
	header, err := (FamilyParts{evidenceCodecReader{reader}}).header(ctx, familyPrefix(key))
	if errors.Is(err, ErrNotFound) {
		if expected != "" {
			return CompactFamilyRemovalTarget{}, ErrReadChanged
		}
	} else if err != nil {
		return CompactFamilyRemovalTarget{}, err
	} else if header.Digest != expected || expected == "" {
		return CompactFamilyRemovalTarget{}, ErrReadChanged
	}
	if strings.HasPrefix(key, "trap/family/") {
		tx := newEvidenceTransaction(ctx, evidenceCodecReader{reader}, "cleanup-target")
		_, current, err := tx.ReadTrapHeader(key)
		if err == nil {
			signature = current
		} else if !errors.Is(err, frontier.ErrEvidenceMissing) && !errors.Is(err, ErrNotFound) {
			return CompactFamilyRemovalTarget{}, err
		}
		if len(signature) != 64 {
			return CompactFamilyRemovalTarget{}, errors.New("trap cleanup lacks captured signature")
		}
	} else {
		signature = nil
	}
	if strings.HasPrefix(key, "repeated/family/") {
		id := strings.TrimPrefix(key, "repeated/family/")
		modeKey := []byte("native/repeated-event-mode/" + id)
		if raw, err := reader.Get(ctx, modeKey); err == nil {
			var mode repeatedOwnerMode
			if err := json.Unmarshal(raw, &mode); err != nil {
				return CompactFamilyRemovalTarget{}, err
			}
			if mode.Version != 1 || len(mode.Structure) != 64 {
				return CompactFamilyRemovalTarget{}, errors.New("invalid repeated owner cleanup index")
			}
			for _, band := range trap.BandPrefixes("native/repeated-event-band/", mode.Structure) {
				out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: append(band, []byte(id)...)}, Delete: true})
			}
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: modeKey}, Delete: true})
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte("native/repeated-event-gc/" + id)}, Delete: true})
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte("native/repeated-event-reconcile/" + id)}, Delete: true})
		} else if !errors.Is(err, ErrNotFound) {
			return CompactFamilyRemovalTarget{}, err
		}
	}
	job, err := json.Marshal(familyCleanup{Key: key, Generation: expected, Signature: signature})
	if err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: bytes.Clone(out.JobKey), Value: job}})
	for _, suffix := range []string{"head", "compact-repeated", "compact-match", "compact-status"} {
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte(familyPrefix(key) + suffix)}, Delete: true})
	}
	if strings.HasPrefix(key, "trap/family/") {
		id := strings.TrimPrefix(key, "trap/family/")
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte("native/trap-owner-mode/" + id)}, Delete: true})
		for _, band := range trap.BandPrefixes("trap/band/", signature) {
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: append(band, []byte(id)...)}, Delete: true})
		}
	}
	buffer := newBufferedEngine(evidenceCodecReader{reader})
	if err := buffer.Commit(ctx, out.Mutations); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	if err := incrementNative(ctx, buffer, "native/evidence-routing"); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	out.Mutations = nil
	for _, row := range buffer.writes {
		out.Mutations = append(out.Mutations, row)
	}
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalTarget{}, err
	}
	return out, nil
}

func PrepareCompactFamilyRemovalPass(ctx context.Context, reader Reader, jobKey []byte) (CompactFamilyRemovalPass, error) {
	if reader == nil {
		return CompactFamilyRemovalPass{}, errors.New("pinned family cleanup reader required")
	}
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	const jobPrefix = "native/family-cleanup/"
	if !bytes.HasPrefix(jobKey, []byte(jobPrefix)) || len(jobKey) != len(jobPrefix)+64 {
		return CompactFamilyRemovalPass{}, errors.New("invalid family cleanup job identity")
	}
	if _, err := hex.DecodeString(string(jobKey[len(jobPrefix):])); err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	raw, err := reader.Get(ctx, jobKey)
	if errors.Is(err, ErrNotFound) {
		return CompactFamilyRemovalPass{Complete: true}, nil
	}
	if err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	var job familyCleanup
	if err := json.Unmarshal(raw, &job); err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	if !evidenceFamily(job.Key) || !bytes.Equal(jobKey, []byte("native/family-cleanup/"+familyHash([]byte(job.Key)))) {
		return CompactFamilyRemovalPass{}, errors.New("invalid durable family cleanup target")
	}
	if job.RetainHead {
		if !strings.HasPrefix(job.Key, "trap/family/") || job.Generation == "" {
			return CompactFamilyRemovalPass{}, errors.New("invalid sanitized family cleanup target")
		}
		h, err := (FamilyParts{evidenceCodecReader{reader}}).header(ctx, familyPrefix(job.Key))
		if err != nil {
			return CompactFamilyRemovalPass{}, err
		}
		if h.Digest != job.Generation || h.TrapLog == nil || h.TrapLog.Checkpoint != h.TrapLog.Sequence {
			return CompactFamilyRemovalPass{}, ErrReadChanged
		}
	}
	prefix := []byte(familyPrefix(job.Key))
	if job.Phase == 1 {
		prefix = familyRetiredPrefix(job.Key)
	} else if job.Phase == 2 && strings.HasPrefix(job.Key, "repeated/family/") {
		prefix = []byte("repeated/member/" + strings.TrimPrefix(job.Key, "repeated/family/") + "/")
	} else if job.Phase != 0 {
		return CompactFamilyRemovalPass{}, errors.New("unknown family cleanup phase")
	}
	if job.After != "" && !bytes.HasPrefix([]byte(job.After), prefix) {
		return CompactFamilyRemovalPass{}, errors.New("family cleanup cursor outside target")
	}
	rows, err := reader.Scan(ctx, prefix, []byte(job.After), 127)
	if err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	out := CompactFamilyRemovalPass{Scanned: len(rows), Mutations: make([]Mutation, 0, len(rows)+2)}
	previous := []byte(job.After)
	for _, row := range rows {
		if !bytes.HasPrefix(row.Key, prefix) || len(previous) > 0 && bytes.Compare(row.Key, previous) <= 0 {
			return CompactFamilyRemovalPass{}, errors.New("family cleanup reader returned an invalid range")
		}
		previous = row.Key
		if job.RetainHead && (bytes.Equal(row.Key, []byte(familyPrefix(job.Key)+"head")) || bytes.Equal(row.Key, trapLogKey(job.Key, "checkpoint"))) {
			continue
		}
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: bytes.Clone(row.Key)}, Delete: true})
	}
	lastPhase := 1
	if strings.HasPrefix(job.Key, "repeated/family/") {
		lastPhase = 2
	}
	if len(rows) == 0 && job.Phase == lastPhase {
		out.Complete = true
		if !job.RetainHead {
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: familyDirectoryKey(job.Key)}, Delete: true})
		}
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: bytes.Clone(jobKey)}, Delete: true})
	} else {
		if len(rows) == 0 {
			job.Phase, job.After = job.Phase+1, ""
		} else {
			job.After = string(rows[len(rows)-1].Key)
		}
		encoded, err := json.Marshal(job)
		if err != nil {
			return CompactFamilyRemovalPass{}, err
		}
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: bytes.Clone(jobKey), Value: encoded}})
	}
	if len(out.Mutations) > 128 {
		return CompactFamilyRemovalPass{}, errors.New("family cleanup exceeds transaction bound")
	}
	if err := ctx.Err(); err != nil {
		return CompactFamilyRemovalPass{}, err
	}
	return out, nil
}
